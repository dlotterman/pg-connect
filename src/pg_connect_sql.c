/*
 * pg_connect: set up the tunnel from SQL.
 *
 * The functions here store the gateway, the peers and the device key in two tables
 * that belong to the extension. The supervisor reads them in the database that
 * pg_connect.database names, and is woken when a change commits. The supervisor never
 * connects to a database itself: a short-lived reader worker reads the tables, sends the
 * setup back through a shared-memory queue, and exits.
 *
 * The device key must not leak to anyone but a superuser (docs/research/sql-setup.md):
 *   - Row-level security without a policy hides the rows from pg_read_all_data.
 *   - Rows are written here, not by the executor, with HEAP_INSERT_NO_LOGICAL, and the
 *     tables have REPLICA IDENTITY NOTHING: logical decoding never sees a value.
 *   - The key columns have no statistics, which pg_read_all_data could read.
 *   - Extension tables are not dumped, and no function returns the private key.
 * There are no indexes to maintain. Every writer holds the same lock.
 */
#include "postgres.h"

#include <sys/socket.h>
#include "fmgr.h"
#include "funcapi.h"
#include "access/genam.h"
#include "access/heapam.h"
#include "access/htup_details.h"
#include "access/table.h"
#include "access/xlog.h"
#include "access/xact.h"
#include "catalog/dependency.h"
#include "catalog/namespace.h"
#include "catalog/objectaccess.h"
#include "catalog/pg_class.h"
#include "catalog/pg_database.h"
#include "catalog/pg_extension.h"
#include "commands/dbcommands.h"
#include "commands/extension.h"
#include "lib/stringinfo.h"
#include "miscadmin.h"
#include "postmaster/bgworker.h"
#include "storage/dsm.h"
#include "storage/proc.h"
#include "storage/shm_mq.h"
#include "storage/fd.h"
#include "storage/ipc.h"
#include "storage/lmgr.h"
#include "utils/builtins.h"
#include "utils/inet.h"
#include "utils/lsyscache.h"
#include "utils/memutils.h"
#include "utils/rel.h"
#include "utils/snapmgr.h"
#include "utils/tuplestore.h"
#include "pg_connect.h"

#define PGC_SCHEMA "pgconnect"
#define HEX_KEY_LENGTH 64
#define MAX_PEERS 1000
/*
 * 127.0.1.17, where automatic loopback sources start, and the last one. An address is
 * handed out automatically only once: pg_hba.conf may still have a rule for a peer that
 * was denied, and a new peer must not inherit it.
 */
#define FIRST_SOURCE 0x7f000111
#define LAST_SOURCE 0x7f00fffe

/* Columns of pgconnect.settings, in order. The table has one row, or none. */
enum
{
    SET_AUTHORITY, SET_VPC, SET_STARTED, SET_PRIVATE, SET_PUBLIC, SET_NEXT_PRIVATE, SET_NEXT_PUBLIC, SET_NEXT_SOURCE,
    SET_STARTED_TIMELINE, SET_STARTED_INSTANCE, SET_STARTED_BOOT, SET_REQUIRE_TLS,
    SET_COLUMNS
};
enum { PEER_PREFIX, PEER_SOURCE, PEER_COLUMNS };

typedef struct Settings
{
    Datum values[SET_COLUMNS];
    bool nulls[SET_COLUMNS];
} Settings;

/* What to do when this transaction commits. */
typedef struct Pending
{
    bool wake;                  /* wake the supervisor */
    bool change;                /* the setup changed: PREPARE TRANSACTION would hide it */
    bool start;                 /* pg_connect_start() ran: unpark */
} Pending;

/* The flags as they were when a subtransaction began, to restore if it rolls back. */
typedef struct SavedPending
{
    SubTransactionId subid;
    Pending pending;
    struct SavedPending *next;
} SavedPending;

static Pending pending;
static SavedPending *saved_pending = NULL;  /* in TopTransactionContext */
static object_access_hook_type previous_object_access_hook = NULL;

/* ---- Wake the supervisor when a change commits -------------------------- */

static void
xact_callback(XactEvent event, void *arg)
{
    switch (event)
    {
        case XACT_EVENT_PRE_PREPARE:
            /* COMMIT PREPARED, perhaps in another session, would tell nobody. */
            if (pending.change)
                ereport(ERROR, (errcode(ERRCODE_FEATURE_NOT_SUPPORTED),
                                errmsg("cannot PREPARE a transaction that changed the pg_connect setup")));
            break;
        case XACT_EVENT_COMMIT:
            if (pending.wake)
                pgc_wake_supervisor(pending.start);
            memset(&pending, 0, sizeof(pending));
            saved_pending = NULL;
            break;
        case XACT_EVENT_ABORT:
        case XACT_EVENT_PREPARE:
            memset(&pending, 0, sizeof(pending));
            saved_pending = NULL;
            break;
        default:
            break;
    }
}

/* A rolled-back savepoint takes back what its functions asked for. */
static void
subxact_callback(SubXactEvent event, SubTransactionId mySubid, SubTransactionId parentSubid, void *arg)
{
    switch (event)
    {
        case SUBXACT_EVENT_START_SUB:
        {
            SavedPending *saved = MemoryContextAlloc(TopTransactionContext, sizeof(SavedPending));

            saved->subid = mySubid;
            saved->pending = pending;
            saved->next = saved_pending;
            saved_pending = saved;
            break;
        }
        case SUBXACT_EVENT_COMMIT_SUB:
        case SUBXACT_EVENT_ABORT_SUB:
            if (saved_pending != NULL && saved_pending->subid == mySubid)
            {
                SavedPending *saved = saved_pending;

                if (event == SUBXACT_EVENT_ABORT_SUB)
                    pending = saved->pending;
                saved_pending = saved->next;
                pfree(saved);
            }
            break;
        default:
            break;
    }
}

/*
 * CREATE, ALTER and DROP EXTENSION change what the supervisor finds. Any extension will
 * do: the supervisor reads its setup again, which is cheap. Dropping pg_connect must stop
 * the tunnel, so it also counts as a change that can't be prepared.
 */
static void
object_access(ObjectAccessType access, Oid classId, Oid objectId, int subId, void *arg)
{
    if (previous_object_access_hook)
        previous_object_access_hook(access, classId, objectId, subId, arg);
    if (access != OAT_POST_CREATE && access != OAT_POST_ALTER && access != OAT_DROP)
        return;
    /*
     * A database that is created (perhaps from a template with the extension), renamed
     * or dropped may be pg_connect.database: read the setup again.
     */
    if (classId == DatabaseRelationId)
    {
        pending.wake = true;
        return;
    }
    if (classId != ExtensionRelationId)
        return;
    pending.wake = true;
    if (access == OAT_DROP)
    {
        char *name = get_extension_name(objectId);

        if (name != NULL && strcmp(name, "pg_connect") == 0)
            pending.change = true;
    }
}

void
pgc_sql_init(void)
{
    RegisterXactCallback(xact_callback, NULL);
    RegisterSubXactCallback(subxact_callback, NULL);
    previous_object_access_hook = object_access_hook;
    object_access_hook = object_access;
}

/* ---- Tables ------------------------------------------------------------- */

/*
 * InvalidOid unless the table belongs to the extension. Anyone who can create a schema
 * in this database could otherwise offer the supervisor a setup of their own.
 */
static Oid
table_oid(const char *name)
{
    Oid extension = get_extension_oid("pg_connect", true);
    Oid schema = get_namespace_oid(PGC_SCHEMA, true);
    Oid table = OidIsValid(schema) ? get_relname_relid(name, schema) : InvalidOid;

    if (!OidIsValid(extension) || !OidIsValid(table) ||
        getExtensionOfObject(RelationRelationId, table) != extension)
        return InvalidOid;
    return table;
}

static void
check_columns(Relation rel, int expected)
{
    if (RelationGetDescr(rel)->natts != expected)
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("table %s.%s doesn't match the loaded pg_connect library", PGC_SCHEMA, RelationGetRelationName(rel)),
                        errhint("Run ALTER EXTENSION pg_connect UPDATE.")));
}

static Relation
open_table(const char *name, int columns, LOCKMODE lock)
{
    Oid oid = table_oid(name);
    Relation rel;

    if (!OidIsValid(oid))
        ereport(ERROR, (errcode(ERRCODE_UNDEFINED_TABLE),
                        errmsg("the pg_connect extension has no table %s.%s in this database", PGC_SCHEMA, name),
                        errhint("Run CREATE EXTENSION pg_connect, or ALTER EXTENSION pg_connect UPDATE.")));
    rel = table_open(oid, lock);
    check_columns(rel, columns);
    return rel;
}

typedef struct TableScan
{
    Relation rel;
    Snapshot snapshot;
    SysScanDesc scan;
} TableScan;

/*
 * With no snapshot, reads the newest committed rows and this transaction's own, at any
 * isolation level.
 */
static void
begin_scan_at(TableScan *s, Relation rel, Snapshot snapshot)
{
    s->rel = rel;
    s->snapshot = RegisterSnapshot(snapshot ? snapshot : GetLatestSnapshot());
    s->scan = systable_beginscan(rel, InvalidOid, false, s->snapshot, 0, NULL);
}

static void
begin_scan(TableScan *s, Relation rel)
{
    begin_scan_at(s, rel, NULL);
}

static void
end_scan(TableScan *s)
{
    systable_endscan(s->scan);
    UnregisterSnapshot(s->snapshot);
}

static void
insert_row(Relation rel, Datum *values, bool *nulls)
{
    HeapTuple tuple = heap_form_tuple(RelationGetDescr(rel), values, nulls);

    heap_insert(rel, tuple, GetCurrentCommandId(true), HEAP_INSERT_NO_LOGICAL, NULL);
    heap_freetuple(tuple);
    CommandCounterIncrement();
}

/* Call CommandCounterIncrement() after the scan, so that later scans don't see the row. */
static void
delete_row(Relation rel, HeapTuple tuple)
{
    ItemPointerData tid = tuple->t_self;
    simple_heap_delete(rel, &tid);
}

/* Returns false, and empty settings, when there is no row yet. */
static bool
load_settings_at(Relation rel, Settings *s, Snapshot snapshot)
{
    TableScan scan;
    HeapTuple tuple;
    int i;

    for (i = 0; i < SET_COLUMNS; i++)
        s->nulls[i] = true;
    s->values[SET_STARTED] = BoolGetDatum(false);
    s->nulls[SET_STARTED] = false;
    s->values[SET_REQUIRE_TLS] = BoolGetDatum(true);
    s->nulls[SET_REQUIRE_TLS] = false;
    begin_scan_at(&scan, rel, snapshot);
    tuple = systable_getnext(scan.scan);
    if (tuple != NULL)
        heap_deform_tuple(heap_copytuple(tuple), RelationGetDescr(rel), s->values, s->nulls);
    end_scan(&scan);
    return tuple != NULL;
}

static bool
load_settings(Relation rel, Settings *s)
{
    return load_settings_at(rel, s, NULL);
}

static void
store_settings(Relation rel, Settings *s)
{
    TableScan scan;
    HeapTuple tuple;

    begin_scan(&scan, rel);
    while ((tuple = systable_getnext(scan.scan)) != NULL)
        delete_row(rel, tuple);
    end_scan(&scan);
    insert_row(rel, s->values, s->nulls);
}

static char *
get_text(const Settings *s, int column)
{
    return s->nulls[column] ? NULL : TextDatumGetCString(s->values[column]);
}

static void
set_text(Settings *s, int column, const char *value)
{
    s->nulls[column] = value == NULL;
    s->values[column] = value == NULL ? (Datum) 0 : CStringGetTextDatum(value);
}

static void
check_database(void)
{
    const char *current;

    if (!pgc_preloaded())
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("pg_connect must be loaded at server start"),
                        errhint("Add pg_connect to shared_preload_libraries, and restart PostgreSQL.")));
    current = get_database_name(MyDatabaseId);
    if (current == NULL || strcmp(current, pgc_database) != 0)
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("pg_connect is set up in database \"%s\", not in this one", pgc_database),
                        errhint("Connect to that database, or change pg_connect.database and restart PostgreSQL.")));
}

/* Opens the settings table for a change. Its lock serializes all changes. */
static Relation
begin_change(const char *function)
{
    check_database();
    PreventCommandIfReadOnly(function);
    PreventCommandIfParallelMode(function);
    return open_table("settings", SET_COLUMNS, ShareRowExclusiveLock);
}

static void
end_change(Relation rel)
{
    table_close(rel, NoLock);
    pending.wake = pending.change = true;
}

/* ---- Device key --------------------------------------------------------- */

/*
 * The helper makes the key, so that this library needs no Ed25519 code. The key comes
 * back through a pipe: it is never on a command line, in a file, or in a log.
 */
static void
generate_key(char *private_key, char *public_key)
{
    const char *problem = pgc_helper_problem();
    const char *p;
    StringInfoData command;
    char line[2 * HEX_KEY_LENGTH + 8];
    FILE *pipe;
    bool ok;
    int status;

    if (problem != NULL)
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("cannot run the pg-connect helper \"%s\"", pgc_helper_path()), errdetail("%s", problem)));
    initStringInfo(&command);
    appendStringInfoChar(&command, '\'');
    for (p = pgc_helper_path(); *p; p++)
    {
        if (*p == '\'')
            appendStringInfoString(&command, "'\\''");
        else
            appendStringInfoChar(&command, *p);
    }
    appendStringInfoString(&command, "' keygen --key-file -");
    pipe = OpenPipeStream(command.data, "r");
    if (pipe == NULL)
        ereport(ERROR, (errcode_for_file_access(), errmsg("could not run the pg-connect helper: %m")));
    ok = fgets(line, sizeof(line), pipe) != NULL && strlen(line) == 2 * HEX_KEY_LENGTH + 2 &&
        strspn(line, "0123456789abcdef") == HEX_KEY_LENGTH && line[HEX_KEY_LENGTH] == ' ' &&
        strspn(line + HEX_KEY_LENGTH + 1, "0123456789abcdef") == HEX_KEY_LENGTH;
    status = ClosePipeStream(pipe);
    if (!ok || status != 0)
        ereport(ERROR, (errcode(ERRCODE_EXTERNAL_ROUTINE_EXCEPTION),
                        errmsg("the pg-connect helper did not create a key"),
                        errhint("Check that \"%s\" is the helper of this pg_connect version. The server log may say more.", pgc_helper_path())));
    pgc_strlcpy(private_key, line, HEX_KEY_LENGTH + 1);
    pgc_strlcpy(public_key, line + HEX_KEY_LENGTH + 1, HEX_KEY_LENGTH + 1);
    explicit_bzero(line, sizeof(line));
}

PG_FUNCTION_INFO_V1(pg_connect_public_key);
Datum
pg_connect_public_key(PG_FUNCTION_ARGS)
{
    Settings s;
    Relation rel;
    char private_key[HEX_KEY_LENGTH + 1], public_key[HEX_KEY_LENGTH + 1];

    check_database();
    rel = open_table("settings", SET_COLUMNS, AccessShareLock);
    load_settings(rel, &s);
    table_close(rel, AccessShareLock);
    if (!s.nulls[SET_PUBLIC])
        PG_RETURN_DATUM(s.values[SET_PUBLIC]);

    rel = begin_change("pg_connect_public_key()");
    load_settings(rel, &s);     /* someone else may have been faster */
    if (s.nulls[SET_PUBLIC])
    {
        generate_key(private_key, public_key);
        set_text(&s, SET_PRIVATE, private_key);
        set_text(&s, SET_PUBLIC, public_key);
        store_settings(rel, &s);
        explicit_bzero(private_key, sizeof(private_key));
    }
    end_change(rel);
    PG_RETURN_DATUM(s.values[SET_PUBLIC]);
}

/*
 * Two steps, because the new key has to be registered before it works: the first call
 * creates it and leaves the tunnel alone, and the second, with apply, switches to it.
 */
PG_FUNCTION_INFO_V1(pg_connect_rotate_key);
Datum
pg_connect_rotate_key(PG_FUNCTION_ARGS)
{
    bool apply = !PG_ARGISNULL(0) && PG_GETARG_BOOL(0);
    Relation rel = begin_change("pg_connect_rotate_key()");
    Settings s;
    Datum result;

    load_settings(rel, &s);
    if (s.nulls[SET_PUBLIC])
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("there is no device key to replace"),
                        errhint("Run pg_connect_public_key() to create the first one.")));
    if (apply)
    {
        if (s.nulls[SET_NEXT_PUBLIC])
            ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                            errmsg("there is no new device key to switch to"),
                            errhint("Run pg_connect_rotate_key(), and register the public key that it returns.")));
        s.values[SET_PRIVATE] = s.values[SET_NEXT_PRIVATE];
        s.values[SET_PUBLIC] = s.values[SET_NEXT_PUBLIC];
        set_text(&s, SET_NEXT_PRIVATE, NULL);
        set_text(&s, SET_NEXT_PUBLIC, NULL);
        store_settings(rel, &s);
        result = s.values[SET_PUBLIC];
    }
    else
    {
        if (s.nulls[SET_NEXT_PUBLIC])
        {
            char private_key[HEX_KEY_LENGTH + 1], public_key[HEX_KEY_LENGTH + 1];
            generate_key(private_key, public_key);
            set_text(&s, SET_NEXT_PRIVATE, private_key);
            set_text(&s, SET_NEXT_PUBLIC, public_key);
            store_settings(rel, &s);
            explicit_bzero(private_key, sizeof(private_key));
        }
        result = s.values[SET_NEXT_PUBLIC];
    }
    end_change(rel);
    PG_RETURN_DATUM(result);
}

/* ---- Settings ----------------------------------------------------------- */

PG_FUNCTION_INFO_V1(pg_connect_configure);
Datum
pg_connect_configure(PG_FUNCTION_ARGS)
{
    char *authority = PG_ARGISNULL(0) ? NULL : text_to_cstring(PG_GETARG_TEXT_PP(0));
    char *vpc = PG_ARGISNULL(1) ? NULL : text_to_cstring(PG_GETARG_TEXT_PP(1));
    const char *detail;
    Relation rel;
    Settings s;

    /* A NULL argument keeps the stored value. */
    if ((authority != NULL && authority[0] == '\0') || (vpc != NULL && vpc[0] == '\0'))
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authority and vpc can't be empty")));
    if (authority != NULL && (detail = pgc_validate_authority(authority)) != NULL)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("invalid authority \"%s\"", authority), errdetail("%s", detail)));
    if (vpc != NULL && (detail = pgc_validate_vpc(vpc)) != NULL)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("invalid vpc \"%s\"", vpc), errdetail("%s", detail)));
    rel = begin_change("pg_connect_configure()");
    load_settings(rel, &s);
    if (authority != NULL)
        set_text(&s, SET_AUTHORITY, authority);
    if (vpc != NULL)
        set_text(&s, SET_VPC, vpc);
    if (s.nulls[SET_AUTHORITY] || s.nulls[SET_VPC])
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("authority and vpc are required"),
                        errhint("Pass the values that registration printed.")));
    if (!PG_ARGISNULL(2))
    {
        if (!PG_GETARG_BOOL(2) && DatumGetBool(s.values[SET_REQUIRE_TLS]) && !superuser())
            ereport(ERROR, (errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
                            errmsg("only a superuser can turn off the TLS check")));
        s.values[SET_REQUIRE_TLS] = BoolGetDatum(PG_GETARG_BOOL(2));
    }
    store_settings(rel, &s);
    end_change(rel);
    PG_RETURN_VOID();
}

PG_FUNCTION_INFO_V1(pg_connect_start);
Datum
pg_connect_start(PG_FUNCTION_ARGS)
{
    Relation rel = begin_change("pg_connect_start()");
    Relation peers;
    TableScan scan;
    Settings s;

    load_settings(rel, &s);
    if (s.nulls[SET_PRIVATE] || s.nulls[SET_AUTHORITY])
        ereport(ERROR, (errcode(ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE),
                        errmsg("pg_connect isn't set up yet"),
                        s.nulls[SET_PRIVATE] ?
                        errhint("Run pg_connect_public_key(), register the key that it returns, and then run pg_connect_configure().") :
                        errhint("Run pg_connect_configure() with the values that registration printed.")));
    peers = open_table("peers", PEER_COLUMNS, AccessShareLock);
    begin_scan(&scan, peers);
    if (systable_getnext(scan.scan) == NULL)
        ereport(NOTICE, (errmsg("no peer can connect yet"), errhint("Admit peers with pg_connect_allow().")));
    end_scan(&scan);
    table_close(peers, AccessShareLock);
    s.values[SET_STARTED] = BoolGetDatum(true);
    /* Where it ran: a promoted standby or a restored copy doesn't start by itself. */
    s.values[SET_STARTED_TIMELINE] = Int64GetDatum((int64) GetWALInsertionTimeLine());
    s.nulls[SET_STARTED_TIMELINE] = false;
    set_text(&s, SET_STARTED_INSTANCE, pgc_instance);
    /* And when: with pg_connect.autostart off, only a start since this boot counts. */
    s.values[SET_STARTED_BOOT] = Int64GetDatum((int64) pgc_boot());
    s.nulls[SET_STARTED_BOOT] = false;
    store_settings(rel, &s);
    end_change(rel);
    pending.start = true;
    PG_RETURN_VOID();
}

PG_FUNCTION_INFO_V1(pg_connect_stop);
Datum
pg_connect_stop(PG_FUNCTION_ARGS)
{
    Relation rel = begin_change("pg_connect_stop()");
    Settings s;

    if (load_settings(rel, &s) && DatumGetBool(s.values[SET_STARTED]))
    {
        s.values[SET_STARTED] = BoolGetDatum(false);
        store_settings(rel, &s);
    }
    end_change(rel);
    pending.start = false;
    PG_RETURN_VOID();
}

/* ---- Peers -------------------------------------------------------------- */

/* The same rules as helper/internal/policy, so that the helper accepts what is stored. */
static void
check_prefix(inet *prefix)
{
    static const unsigned char mapped[12] = {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff};
    char *text = DatumGetCString(DirectFunctionCall1(cidr_out, InetPGetDatum(prefix)));

    if (ip_family(prefix) != PGSQL_AF_INET6)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("\"%s\" is not an IPv6 prefix", text),
                        errdetail("Peers on a gVPC have IPv6 addresses.")));
    /* PostgreSQL prints a few old IPv4-in-IPv6 forms in a way the helper doesn't. */
    if (memcmp(ip_addr(prefix), mapped, sizeof(mapped)) == 0 || strchr(text, '.') != NULL)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("\"%s\" is an IPv4 address in IPv6 form", text)));
}

static uint32
source_number(inet *source)
{
    const unsigned char *a = ip_addr(source);

    if (ip_family(source) != PGSQL_AF_INET || ip_bits(source) != 32 || a[0] != 127)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("source must be one IPv4 address in 127.0.0.0/8")));
    if (a[1] == 0 && a[2] == 0 && a[3] == 1)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("source must not be 127.0.0.1"),
                        errdetail("Rules in pg_hba.conf for 127.0.0.1 often trust local programs.")));
    return (uint32) a[0] << 24 | (uint32) a[1] << 16 | (uint32) a[2] << 8 | a[3];
}

PG_FUNCTION_INFO_V1(pg_connect_allow);
Datum
pg_connect_allow(PG_FUNCTION_ARGS)
{
    Relation lock, rel;
    TableScan scan;
    HeapTuple tuple;
    Settings s;
    inet *prefix;
    uint32 chosen = 0, next;
    uint32 used[MAX_PEERS];
    int nused = 0, i;
    bool exists = false, changed = true;
    Datum values[PEER_COLUMNS];
    bool nulls[PEER_COLUMNS] = {false, false};
    char text[16];

    if (PG_ARGISNULL(0))
        ereport(ERROR, (errcode(ERRCODE_NULL_VALUE_NOT_ALLOWED), errmsg("prefix must not be null")));
    prefix = PG_GETARG_INET_PP(0);
    check_prefix(prefix);
    if (!PG_ARGISNULL(1))
    {
        chosen = source_number(PG_GETARG_INET_PP(1));
        /* A chosen address could be one that pg_hba.conf trusts (docs/research/sql-admin.md). */
        if (!superuser())
            ereport(ERROR, (errcode(ERRCODE_INSUFFICIENT_PRIVILEGE),
                            errmsg("only a superuser can choose the source address"),
                            errhint("Leave out source: pg_connect_allow() then picks a new address.")));
    }
    lock = begin_change("pg_connect_allow()");
    load_settings(lock, &s);
    next = s.nulls[SET_NEXT_SOURCE] ? FIRST_SOURCE : (uint32) Max(DatumGetInt64(s.values[SET_NEXT_SOURCE]), FIRST_SOURCE);
    rel = open_table("peers", PEER_COLUMNS, RowExclusiveLock);
    begin_scan(&scan, rel);
    while ((tuple = systable_getnext(scan.scan)) != NULL)
    {
        uint32 source;

        heap_deform_tuple(tuple, RelationGetDescr(rel), values, nulls);
        source = source_number(DatumGetInetPP(values[PEER_SOURCE]));
        if (DatumGetBool(DirectFunctionCall2(network_eq, values[PEER_PREFIX], InetPGetDatum(prefix))))
        {
            exists = true;
            if (chosen == 0)
                chosen = source;        /* keep it */
            changed = chosen != source;
            if (changed)
                delete_row(rel, tuple);
        }
        else if (nused < MAX_PEERS)
            used[nused++] = source;
    }
    end_scan(&scan);
    if (!exists && nused >= MAX_PEERS)
        ereport(ERROR, (errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED), errmsg("cannot have more than %d peer rules", MAX_PEERS)));
    if (chosen == 0)
    {
        for (chosen = next; chosen <= LAST_SOURCE; chosen++)
        {
            for (i = 0; i < nused && used[i] != chosen; i++)
                ;
            if (i == nused)
                break;
        }
        if (chosen > LAST_SOURCE)
            ereport(ERROR, (errcode(ERRCODE_PROGRAM_LIMIT_EXCEEDED),
                            errmsg("every loopback address for automatic use has been handed out"),
                            errhint("Pass the source address to pg_connect_allow().")));
    }
    /* An explicit address in the automatic range also moves the counter past it. */
    if (chosen >= next && chosen <= LAST_SOURCE)
    {
        s.values[SET_NEXT_SOURCE] = Int64GetDatum((int64) chosen + 1);
        s.nulls[SET_NEXT_SOURCE] = false;
        store_settings(lock, &s);
    }
    snprintf(text, sizeof(text), "%u.%u.%u.%u", chosen >> 24, chosen >> 16 & 255, chosen >> 8 & 255, chosen & 255);
    values[PEER_PREFIX] = InetPGetDatum(prefix);
    values[PEER_SOURCE] = DirectFunctionCall1(inet_in, CStringGetDatum(text));
    if (changed)
        insert_row(rel, values, nulls);
    table_close(rel, NoLock);
    end_change(lock);
    PG_RETURN_DATUM(values[PEER_SOURCE]);
}

PG_FUNCTION_INFO_V1(pg_connect_deny);
Datum
pg_connect_deny(PG_FUNCTION_ARGS)
{
    Datum prefix = PG_GETARG_DATUM(0);
    Relation lock = begin_change("pg_connect_deny()");
    Relation rel = open_table("peers", PEER_COLUMNS, RowExclusiveLock);
    TableScan scan;
    HeapTuple tuple;
    bool found = false;

    begin_scan(&scan, rel);
    while ((tuple = systable_getnext(scan.scan)) != NULL)
    {
        bool isnull;
        Datum value = heap_getattr(tuple, PEER_PREFIX + 1, RelationGetDescr(rel), &isnull);

        if (!isnull && DatumGetBool(DirectFunctionCall2(network_eq, value, prefix)))
        {
            delete_row(rel, tuple);
            found = true;
        }
    }
    end_scan(&scan);
    CommandCounterIncrement();
    table_close(rel, NoLock);
    end_change(lock);
    PG_RETURN_BOOL(found);
}

PG_FUNCTION_INFO_V1(pg_connect_peers);
Datum
pg_connect_peers(PG_FUNCTION_ARGS)
{
    ReturnSetInfo *rsinfo = (ReturnSetInfo *) fcinfo->resultinfo;
    Relation rel;
    TableScan scan;
    HeapTuple tuple;

    check_database();
#if PG_VERSION_NUM >= 160000
    InitMaterializedSRF(fcinfo, 0);
#else
    SetSingleFuncCall(fcinfo, 0);
#endif
    rel = open_table("peers", PEER_COLUMNS, AccessShareLock);
    begin_scan(&scan, rel);
    while ((tuple = systable_getnext(scan.scan)) != NULL)
    {
        Datum values[PEER_COLUMNS];
        bool nulls[PEER_COLUMNS];

        heap_deform_tuple(tuple, RelationGetDescr(rel), values, nulls);
        tuplestore_putvalues(rsinfo->setResult, rsinfo->setDesc, values, nulls);
    }
    end_scan(&scan);
    table_close(rel, AccessShareLock);
    return (Datum) 0;
}

/* ---- The supervisor's side ---------------------------------------------- */

/* Never waits behind a lock: the supervisor has a helper to look after. */
static Relation
try_open_table(const char *name, int columns, bool *missing)
{
    Oid oid = table_oid(name);
    Relation rel;

    *missing = !OidIsValid(oid);
    if (*missing || !ConditionalLockRelationOid(oid, AccessShareLock))
        return NULL;
    rel = try_table_open(oid, NoLock);
    if (rel == NULL)
        UnlockRelationOid(oid, AccessShareLock);
    else
        check_columns(rel, columns);
    return rel;
}

/*
 * Read the setup in a transaction of its own, into the current memory context. Returns
 * false when a table is locked; the caller tries again later.
 */
bool
pgc_sql_read(PgcSqlConfig *config)
{
    MemoryContext context = CurrentMemoryContext;
    Relation settings, peers = NULL;
    bool missing = false, missing_peers = false, done;

    SetCurrentStatementStartTimestamp();
    StartTransactionCommand();
    settings = try_open_table("settings", SET_COLUMNS, &missing);
    if (settings != NULL)
        peers = try_open_table("peers", PEER_COLUMNS, &missing_peers);
    if (missing || missing_peers)
    {
        memset(config, 0, sizeof(*config));
        config->authority = config->vpc = config->private_key = config->policy = config->started_instance = "";
    }
    else if (settings != NULL && peers != NULL)
    {
        Settings s;
        TableScan scan;
        HeapTuple tuple;
        StringInfoData policy;
        char *authority, *vpc, *key, *instance;
        MemoryContext previous;
        /* One snapshot, so that a commit between the two scans can't mix two setups. */
        Snapshot snapshot = RegisterSnapshot(GetLatestSnapshot());

        load_settings_at(settings, &s, snapshot);
        authority = get_text(&s, SET_AUTHORITY);
        vpc = get_text(&s, SET_VPC);
        key = get_text(&s, SET_PRIVATE);
        instance = get_text(&s, SET_STARTED_INSTANCE);
        initStringInfo(&policy);
        appendStringInfoString(&policy, "# from pg_connect_allow()\n");     /* never empty */
        begin_scan_at(&scan, peers, snapshot);
        while ((tuple = systable_getnext(scan.scan)) != NULL)
        {
            Datum values[PEER_COLUMNS];
            bool nulls[PEER_COLUMNS];
            heap_deform_tuple(tuple, RelationGetDescr(peers), values, nulls);
            appendStringInfo(&policy, "%s %s\n",
                             DatumGetCString(DirectFunctionCall1(cidr_out, values[PEER_PREFIX])),
                             DatumGetCString(DirectFunctionCall1(inet_out, values[PEER_SOURCE])));
        }
        end_scan(&scan);
        UnregisterSnapshot(snapshot);
        previous = MemoryContextSwitchTo(context);
        config->installed = true;
        config->started = DatumGetBool(s.values[SET_STARTED]);
        config->authority = pstrdup(authority ? authority : "");
        config->vpc = pstrdup(vpc ? vpc : "");
        config->private_key = pstrdup(key ? key : "");
        config->policy = pstrdup(policy.data);
        config->started_instance = pstrdup(instance ? instance : "");
        config->started_timeline = s.nulls[SET_STARTED_TIMELINE] ? 0 : (uint32) DatumGetInt64(s.values[SET_STARTED_TIMELINE]);
        config->started_boot = s.nulls[SET_STARTED_BOOT] ? 0 : (uint64) DatumGetInt64(s.values[SET_STARTED_BOOT]);
        config->timeline = GetWALInsertionTimeLine();
        config->require_tls = DatumGetBool(s.values[SET_REQUIRE_TLS]);
        config->key_pending = !s.nulls[SET_NEXT_PUBLIC];
        MemoryContextSwitchTo(previous);
    }
    done = missing || missing_peers || (settings != NULL && peers != NULL);
    if (peers != NULL)
        table_close(peers, AccessShareLock);
    if (settings != NULL)
        table_close(settings, AccessShareLock);
    CommitTransactionCommand();
    MemoryContextSwitchTo(context);
    return done;
}

/* ---- The reader worker -------------------------------------------------- */

/*
 * The reader's result, one message: 'B' when a table is locked (read again later), or
 * 'S' followed by the installed, started and require_tls flags and eight strings, each ending in
 * NUL: authority, vpc, key, policy, the instance, timeline and boot where
 * pg_connect_start() last ran, and the current timeline. The private key passes only through this queue, never the log.
 */
static PgcReaderShared *reader_shared = NULL;
static emit_log_hook_type previous_log_hook = NULL;

/*
 * Record the code of each error for the supervisor. PostgreSQL calls context callbacks
 * for every ERROR and FATAL whatever the log settings, so the last code recorded is the
 * one the reader stops on, such as a FATAL from connecting. The log hook runs only for
 * messages that are logged, so it supplies the text when it can.
 */
static void
reader_error_context(void *arg)
{
    reader_shared->sqlerrcode = geterrcode();
    reader_shared->message[0] = '\0';
}

static void
reader_log(ErrorData *edata)
{
    if (previous_log_hook)
        previous_log_hook(edata);
    if (edata->elevel >= ERROR && edata->sqlerrcode == reader_shared->sqlerrcode)
        pgc_strlcpy(reader_shared->message, edata->message ? edata->message : "", sizeof(reader_shared->message));
}

void
pg_connect_reader_main(Datum arg)
{
    dsm_segment *seg;
    shm_mq *mq;
    shm_mq_handle *mqh;
    PgcSqlConfig config;
    StringInfoData message;
    ErrorContextCallback context;
    bool done;

    BackgroundWorkerUnblockSignals();
    seg = dsm_attach(DatumGetUInt32(arg));
    if (seg == NULL)
        proc_exit(0);               /* the supervisor gave up on this read */
    reader_shared = dsm_segment_address(seg);
    previous_log_hook = emit_log_hook;
    emit_log_hook = reader_log;
    context.callback = reader_error_context;
    context.arg = NULL;
    context.previous = error_context_stack;
    error_context_stack = &context;
    mq = (shm_mq *) ((char *) reader_shared + MAXALIGN(sizeof(PgcReaderShared)));
    shm_mq_set_sender(mq, MyProc);
    mqh = shm_mq_attach(mq, seg, NULL);

    BackgroundWorkerInitializeConnection(pgc_database, NULL, 0);
    done = pgc_sql_read(&config);

    initStringInfo(&message);
    if (!done)
        appendStringInfoChar(&message, 'B');
    else
    {
        appendStringInfoChar(&message, 'S');
        appendStringInfoChar(&message, config.installed ? 1 : 0);
        appendStringInfoChar(&message, config.started ? 1 : 0);
        appendStringInfoChar(&message, config.require_tls ? 1 : 0);
        appendStringInfoChar(&message, config.key_pending ? 1 : 0);
        appendBinaryStringInfo(&message, config.authority, strlen(config.authority) + 1);
        appendBinaryStringInfo(&message, config.vpc, strlen(config.vpc) + 1);
        appendBinaryStringInfo(&message, config.private_key, strlen(config.private_key) + 1);
        appendBinaryStringInfo(&message, config.policy, strlen(config.policy) + 1);
        appendBinaryStringInfo(&message, config.started_instance, strlen(config.started_instance) + 1);
        appendStringInfo(&message, "%u", config.started_timeline);
        appendStringInfoChar(&message, '\0');
        appendStringInfo(&message, UINT64_FORMAT, config.started_boot);
        appendStringInfoChar(&message, '\0');
        appendStringInfo(&message, "%u", config.timeline);
        appendStringInfoChar(&message, '\0');
    }
    (void) shm_mq_send(mqh, message.len, message.data, false, true);
    explicit_bzero(message.data, message.len);
    proc_exit(0);
}

/* Take the next NUL-terminated string from the message, or NULL if it is cut short. */
static char *
next_string(const char **data, const char *end)
{
    const char *nul = memchr(*data, '\0', end - *data);
    char *value;

    if (nul == NULL)
        return NULL;
    value = pstrdup(*data);
    *data = nul + 1;
    return value;
}

/*
 * Parse the reader's message into config, in the current memory context. Returns 1 for
 * a setup, 0 when a table was locked, and -1 for a message that doesn't parse.
 */
int
pgc_sql_parse(const char *data, Size length, PgcSqlConfig *config)
{
    const char *end = data + length;
    char *started_timeline, *started_boot, *timeline;

    if (length == 1 && data[0] == 'B')
        return 0;
    if (length < 5 || data[0] != 'S')
        return -1;
    memset(config, 0, sizeof(*config));
    config->installed = data[1] != 0;
    config->started = data[2] != 0;
    config->require_tls = data[3] != 0;
    config->key_pending = data[4] != 0;
    data += 5;
    if ((config->authority = next_string(&data, end)) == NULL ||
        (config->vpc = next_string(&data, end)) == NULL ||
        (config->private_key = next_string(&data, end)) == NULL ||
        (config->policy = next_string(&data, end)) == NULL ||
        (config->started_instance = next_string(&data, end)) == NULL ||
        (started_timeline = next_string(&data, end)) == NULL ||
        (started_boot = next_string(&data, end)) == NULL ||
        (timeline = next_string(&data, end)) == NULL || data != end)
        return -1;
    config->started_timeline = (uint32) pgc_parse_u64(started_timeline);
    config->started_boot = pgc_parse_u64(started_boot);
    config->timeline = (uint32) pgc_parse_u64(timeline);
    return 1;
}
