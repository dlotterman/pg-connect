/*
 * pg_connect: PostgreSQL supervisor for the pg-connect-helper data plane.
 *
 * Ported from pg-iroh's supervisor (public domain). The helper contract is
 * docs/helper-contract.md (launch name pgc-supervised-v2, configuration PGCC0001,
 * status PGCS0002).
 */
#include "postgres.h"
#include "fmgr.h"
#include "funcapi.h"
#include "access/htup_details.h"
#include "access/xact.h"
#include "catalog/pg_type_d.h"
#include "lib/stringinfo.h"
#include "utils/array.h"
#include "utils/timestamp.h"
#include "utils/inet.h"
#include "libpq/pqsignal.h"
#include "miscadmin.h"
#include "postmaster/bgworker.h"
#include "postmaster/postmaster.h"
#include "storage/dsm.h"
#include "storage/ipc.h"
#include "storage/proc.h"
#include "storage/shm_mq.h"
#include "storage/latch.h"
#include "storage/shmem.h"
#include "storage/spin.h"
#include "storage/lwlock.h"
#include "utils/guc.h"
#include "utils/builtins.h"
#include "utils/memutils.h"
#include "utils/wait_event.h"
#include <signal.h>
#include <fcntl.h>
#include <sys/stat.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <netinet/in.h>
#include <arpa/inet.h>
#include <time.h>
#include "parent_death.h"
#include "pg_connect_oauth.h"
#include "pg_connect.h"
#if defined(__linux__)
#include <sys/xattr.h>
#endif
#if defined(__FreeBSD__)
#include <sys/sysctl.h>
#endif
#include <sys/wait.h>
#include <unistd.h>

#define LAUNCH_NAME "pgc-supervised-v2"
#define CONFIG_HEADER "PGCC0001"
/* The helper refuses longer configuration messages (contract section 1). */
#define CONFIG_MAX_BYTES (128 * 1024)
#define PGCS_HEADER "PGCS0002"
#define PGCS_LENGTH 296
#define PGCS_WORDS 36
/* Word 34: flag bits 0-5 and the Landlock ABI in bits 8-15 (contract section 2). */
#define PGCS_SANDBOX_BITS 0xFF3F
#define PGCS_LANDLOCK_ABI_SHIFT 8
#define STALE_MS 3000
/* The package version; test/ci/check_versions.py keeps it equal to pg_connect.control. */
#define PG_CONNECT_VERSION "0.3.0"

PG_MODULE_MAGIC;
PGDLLEXPORT void _PG_init(void);
PGDLLEXPORT void pg_connect_main(Datum arg);

/* GUCs. Strings default to "" and are validated by validate_config(). */
static bool enabled = true;
char *pgc_database = NULL;
char *pgc_instance = NULL;
/* pg_connect.autostart: when the SQL setup's tunnel starts by itself. */
enum { AUTOSTART_SAME_SERVER, AUTOSTART_ALWAYS, AUTOSTART_OFF };
static int autostart = AUTOSTART_SAME_SERVER;
static const struct config_enum_entry autostart_options[] = {
    {"same_server", AUTOSTART_SAME_SERVER, false}, {"always", AUTOSTART_ALWAYS, false},
    {"off", AUTOSTART_OFF, false}, {NULL, 0, false}
};
static char *helper_path = NULL;
static char *authority = NULL;
static char *endpoint = NULL;
static char *server_name = NULL;
static char *vpc = NULL;
static char *ca_file = NULL;
static char *key_file = NULL;
static char *grant_file = NULL;
static char *policy_file = NULL;
static char *backend_address = NULL;
static int listen_port = 5432;
static int http_mode = 0;
static int max_connections = 64;
static int max_pending = 16;
static int max_connections_per_peer = 8;
static int setup_timeout_ms = 10000;
static int drain_timeout_ms = 10000;
static int keepalive_ms = 5000;
static bool sandbox = true;
/* OAuth (PG 18 validator module pg_connect_oauth). The validator reads
 * oauth_socket and oauth_timeout_ms with GetConfigOption(); defining them all
 * here keeps one validated set in the postmaster, visible to every backend. */
static char *oauth_issuer = NULL;
static char *oauth_audience = NULL;
static char *oauth_identity_claim = NULL;
static char *oauth_ca_file = NULL;
static char *oauth_socket = NULL;
static int oauth_timeout_ms = PGC_OAUTH_TIMEOUT_DEFAULT_MS;

static const struct config_enum_entry http_options[] = {
    {"auto", 0, false}, {"h3", 1, false}, {"h2", 2, false}, {NULL, 0, false}
};

/* Only the supervisor writes; SQL observes its current-generation signals. */
typedef struct StatusSnapshot
{
    slock_t mutex;
    bool ready;
    bool sampled;
    uint64 fields[PGCS_WORDS];
    int64 generation;           /* also the last epoch handed out */
    TimestampTz observed;
    /* What the supervisor is doing, for pg_connect_status(). */
    char mode[8];
    char phase[16];
    char detail[256];
    /* SQL setup changes and pg_connect_start() calls since server start. */
    uint64 changes;
    uint64 starts;
    /* Random, and new each time shared memory is set up, as after a crash. Never 0. */
    uint64 boot;
    Latch *latch;               /* the supervisor's, while it runs */
} StatusSnapshot;
static StatusSnapshot *snapshot = NULL;
static shmem_request_hook_type previous_request_hook = NULL;
static shmem_startup_hook_type previous_startup_hook = NULL;

static void
publish_readiness(bool ready)
{
    if (snapshot == NULL)
        return;
    SpinLockAcquire(&snapshot->mutex);
    snapshot->ready = ready;
    if (!ready)
        snapshot->sampled = false;
    SpinLockRelease(&snapshot->mutex);
}

static void
snapshot_request(void)
{
    if (previous_request_hook)
        previous_request_hook();
    RequestAddinShmemSpace(MAXALIGN(sizeof(StatusSnapshot)));
}

static void
snapshot_startup(void)
{
    bool found;
    if (previous_startup_hook)
        previous_startup_hook();
    LWLockAcquire(AddinShmemInitLock, LW_EXCLUSIVE);
    snapshot = ShmemInitStruct("pg_connect status", sizeof(StatusSnapshot), &found);
    if (!found)
    {
        memset(snapshot, 0, sizeof(StatusSnapshot));
        SpinLockInit(&snapshot->mutex);
        while (snapshot->boot == 0)
            if (!pg_strong_random(&snapshot->boot, sizeof(snapshot->boot)))
                elog(FATAL, "pg_connect could not generate a random number");
    }
    LWLockRelease(AddinShmemInitLock);
}

PG_FUNCTION_INFO_V1(pg_connect_version);
Datum
pg_connect_version(PG_FUNCTION_ARGS)
{
    PG_RETURN_TEXT_P(cstring_to_text(PG_CONNECT_VERSION));
}

PG_FUNCTION_INFO_V1(pg_connect_ready);
Datum
pg_connect_ready(PG_FUNCTION_ARGS)
{
    bool ready = false;
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        ready = snapshot->ready;
        SpinLockRelease(&snapshot->mutex);
    }
    PG_RETURN_BOOL(ready);
}

bool
pgc_preloaded(void)
{
    return snapshot != NULL;
}

uint64
pgc_boot(void)
{
    return snapshot != NULL ? snapshot->boot : 0;
}

void
pgc_wake_supervisor(bool start)
{
    Latch *latch;

    if (snapshot == NULL)
        return;
    SpinLockAcquire(&snapshot->mutex);
    snapshot->changes++;
    if (start)
        snapshot->starts++;
    latch = snapshot->latch;
    SpinLockRelease(&snapshot->mutex);
    if (latch != NULL)
        SetLatch(latch);
}

static void
set_phase(const char *mode, const char *phase, const char *detail)
{
    if (snapshot == NULL)
        return;
    SpinLockAcquire(&snapshot->mutex);
    pgc_strlcpy(snapshot->mode, mode, sizeof(snapshot->mode));
    pgc_strlcpy(snapshot->phase, phase, sizeof(snapshot->phase));
    pgc_strlcpy(snapshot->detail, detail ? detail : "", sizeof(snapshot->detail));
    SpinLockRelease(&snapshot->mutex);
}

/* set_phase() with a formatted detail, without allocating: the supervisor runs for months. */
static void
set_phasef(const char *mode, const char *phase, const char *format, ...) pg_attribute_printf(3, 4);
static void
set_phasef(const char *mode, const char *phase, const char *format, ...)
{
    char detail[sizeof(((StatusSnapshot *) NULL)->detail)];
    va_list args;

    va_start(args, format);
    vsnprintf(detail, sizeof(detail), format, args);
    va_end(args);
    set_phase(mode, phase, detail);
}

PG_FUNCTION_INFO_V1(pg_connect_status);
Datum
pg_connect_status(PG_FUNCTION_ARGS)
{
    TupleDesc desc;
    Datum values[3];
    bool nulls[3] = {false, false, false};
    char mode[8], phase[16], detail[256];
    bool ready = false;

    if (get_call_result_type(fcinfo, NULL, &desc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pg_connect_status requires a composite result");
    if (snapshot == NULL)
    {
        nulls[0] = true;
        values[1] = CStringGetTextDatum("not_loaded");
        values[2] = CStringGetTextDatum("Add pg_connect to shared_preload_libraries, and restart PostgreSQL.");
        PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(desc), values, nulls)));
    }
    SpinLockAcquire(&snapshot->mutex);
    memcpy(mode, snapshot->mode, sizeof(mode));
    memcpy(phase, snapshot->phase, sizeof(phase));
    memcpy(detail, snapshot->detail, sizeof(detail));
    ready = snapshot->ready;
    SpinLockRelease(&snapshot->mutex);
    if (phase[0] == '\0')
    {
        nulls[0] = true;
        pgc_strlcpy(phase, "not_running", sizeof(phase));
        pgc_strlcpy(detail, "The supervisor isn't running: pg_connect.enabled is off, or the server is a standby.", sizeof(detail));
    }
    else if (strcmp(phase, "running") == 0)
        pgc_strlcpy(phase, ready ? "ready" : "starting", sizeof(phase));
    if (!nulls[0])
        values[0] = CStringGetTextDatum(mode);
    values[1] = CStringGetTextDatum(phase);
    values[2] = CStringGetTextDatum(detail);
    nulls[2] = detail[0] == '\0';
    PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(desc), values, nulls)));
}

static uint64
monotonic_ms_or_zero(void)
{
    struct timespec now;
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0)
        return 0;
    return (uint64) now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

static Datum
unsigned_numeric(uint64 value)
{
    char buffer[32];
    snprintf(buffer, sizeof(buffer), "%llu", (unsigned long long) value);
    return DirectFunctionCall3(numeric_in, CStringGetDatum(buffer), ObjectIdGetDatum(InvalidOid), Int32GetDatum(-1));
}

static const char *
state_name(uint64 state)
{
    switch (state)
    {
        case 0: return "connecting";
        case 1: return "up";
        case 2: return "fallback";
        case 3: return "down";
        case 4: return "revoked";
    }
    return "unknown";
}

static const char *
transport_name(uint64 transport)
{
    switch (transport)
    {
        case 0: return "none";
        case 1: return "h3";
        case 2: return "h2";
    }
    return "unknown";
}

#define NSTATS_COLUMNS 28
PG_FUNCTION_INFO_V1(pg_connect_stats);
Datum
pg_connect_stats(PG_FUNCTION_ARGS)
{
    StatusSnapshot copy;
    TupleDesc desc;
    Datum values[NSTATS_COLUMNS] = {0};
    bool nulls[NSTATS_COLUMNS];
    uint64 now;
    bool fresh;
    int i;
    /* Columns follow sql/pg_connect--0.3.0.sql; word numbers are contract section 2. */
    static const int numeric_columns[][2] = {
        {3, 0}, {6, 4}, {7, 5}, {8, 6}, {9, 7}, {10, 8}, {11, 9},
        {15, 14}, {16, 15}, {17, 16}, {18, 17}, {19, 18}, {20, 19}, {21, 20},
        {22, 21}, {23, 22}, {24, 23}, {25, 24}, {26, 25}, {27, 26}
    };

    if (get_call_result_type(fcinfo, NULL, &desc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pg_connect_stats requires a composite result");
    memset(&copy, 0, sizeof(copy));
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        memcpy(&copy, snapshot, sizeof(copy));
        SpinLockRelease(&snapshot->mutex);
    }
    /* Read after copying: publication may be newer than an earlier clock read. */
    now = monotonic_ms_or_zero();
    fresh = copy.sampled && now >= copy.fields[1] && now - copy.fields[1] <= STALE_MS;
    for (i = 0; i < NSTATS_COLUMNS; i++)
        nulls[i] = !copy.sampled;
    values[2] = BoolGetDatum(!fresh);
    nulls[2] = false;
    if (copy.sampled)
    {
        const uint64 *f = copy.fields;
        values[0] = Int64GetDatum(copy.generation);
        values[1] = TimestampTzGetDatum(copy.observed);
        for (i = 0; i < (int) lengthof(numeric_columns); i++)
            values[numeric_columns[i][0]] = unsigned_numeric(f[numeric_columns[i][1]]);
        values[4] = CStringGetTextDatum(state_name(f[2]));
        values[5] = CStringGetTextDatum(transport_name(f[3]));
        values[12] = BoolGetDatum(f[10] != 0);
        if (f[10] == 0)
            nulls[13] = true;
        else
        {
            struct in6_addr addr;
            char text[INET6_ADDRSTRLEN];
            int j;
            for (j = 0; j < 8; j++)
            {
                addr.s6_addr[j] = (unsigned char) (f[11] >> (56 - 8 * j));
                addr.s6_addr[8 + j] = (unsigned char) (f[12] >> (56 - 8 * j));
            }
            if (inet_ntop(AF_INET6, &addr, text, sizeof(text)) == NULL)
                elog(ERROR, "could not format address");
            values[13] = DirectFunctionCall1(inet_in, CStringGetDatum(text));
        }
        values[14] = Int64GetDatum((int64) f[13]);   /* validated <= max_connections */
    }
    PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(desc), values, nulls)));
}

#define NRESOURCES_COLUMNS 11
PG_FUNCTION_INFO_V1(pg_connect_resources);
Datum
pg_connect_resources(PG_FUNCTION_ARGS)
{
    StatusSnapshot copy;
    TupleDesc desc;
    Datum values[NRESOURCES_COLUMNS] = {0};
    bool nulls[NRESOURCES_COLUMNS];
    uint64 now;
    bool fresh;
    int i;
    /* The bits of word 34 in the order the column lists them (contract section 2). */
    static const struct { uint64 bit; const char *name; } sandbox_names[] = {
        {1 << 5, "seccomp"}, {1 << 2, "landlock-fs"}, {1 << 3, "landlock-net"},
        {1 << 4, "landlock-scope"}, {1 << 0, "no-new-privs"}, {1 << 1, "not-dumpable"}
    };

    if (get_call_result_type(fcinfo, NULL, &desc) != TYPEFUNC_COMPOSITE)
        elog(ERROR, "pg_connect_resources requires a composite result");
    memset(&copy, 0, sizeof(copy));
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        memcpy(&copy, snapshot, sizeof(copy));
        SpinLockRelease(&snapshot->mutex);
    }
    now = monotonic_ms_or_zero();
    fresh = copy.sampled && now >= copy.fields[1] && now - copy.fields[1] <= STALE_MS;
    for (i = 0; i < NRESOURCES_COLUMNS; i++)
        nulls[i] = !copy.sampled;
    values[2] = BoolGetDatum(!fresh);
    nulls[2] = false;
    if (copy.sampled)
    {
        const uint64 *f = copy.fields;
        Datum on[lengthof(sandbox_names)];
        int n = 0;

        values[0] = Int64GetDatum(copy.generation);
        values[1] = TimestampTzGetDatum(copy.observed);
        for (i = 0; i < 6; i++)
            values[3 + i] = Int64GetDatum((int64) f[28 + i]);   /* validated <= INT64_MAX */
        for (i = 0; i < (int) lengthof(sandbox_names); i++)
            if (f[34] & sandbox_names[i].bit)
                on[n++] = CStringGetTextDatum(sandbox_names[i].name);
        values[9] = PointerGetDatum(n == 0 ? construct_empty_array(TEXTOID) :
                                    construct_array(on, n, TEXTOID, -1, false, TYPALIGN_INT));
        values[10] = Int32GetDatum((int32) ((f[34] >> PGCS_LANDLOCK_ABI_SHIFT) & 0xFF));
    }
    PG_RETURN_DATUM(HeapTupleGetDatum(heap_form_tuple(BlessTupleDesc(desc), values, nulls)));
}

/* ---- GUC validation ---------------------------------------------------- */

/* Strict dotted-decimal IPv4: no DNS, no leading zeros, no whitespace. */
static bool
parse_ipv4(const char *value, const char **end, bool require_loopback)
{
    const char *p = value;
    unsigned int octets[4];
    int i;

    for (i = 0; i < 4; i++)
    {
        const char *start = p;
        unsigned int n = 0;
        while (*p >= '0' && *p <= '9')
        {
            n = n * 10 + (*p++ - '0');
            if (p - start > 3 || n > 255)
                return false;
        }
        if (p == start || (p - start > 1 && *start == '0'))
            return false;
        octets[i] = n;
        if (i < 3 && *p++ != '.')
            return false;
    }
    *end = p;
    return !require_loopback || octets[0] == 127;
}

/*
 * Each validator returns NULL or a detail message. They back the GUC check hooks
 * and also reject_invalid_setting(), see _PG_init.
 */
static const char *
validate_path(const char *v)
{
    return (v[0] == '\0' || v[0] == '/') ? NULL : "Use an absolute path, or an empty value when unconfigured.";
}

static const char *
validate_address(const char *v)
{
    const char *p;
    const char *port;
    unsigned int n = 0;

    if (v[0] == '\0')
        return NULL;
    if (!parse_ipv4(v, &p, true) || *p++ != ':')
        goto invalid;
    port = p;
    while (*p >= '0' && *p <= '9')
    {
        n = n * 10 + (*p++ - '0');
        if (n > 65535)
            goto invalid;
    }
    if (p != port && *p == '\0' && n >= 1)
        return NULL;
invalid:
    return "Use a dotted-decimal IPv4 loopback address and port from 1 through 65535 (for example 127.0.0.1:5432), or an empty value for 127.0.0.1 and the server's port.";
}

/* authority/endpoint/vpc are passed as argv values: refuse control bytes and blanks. */
static const char *
validate_token(const char *v)
{
    const unsigned char *p;
    for (p = (const unsigned char *) v; *p; p++)
        if (*p <= ' ' || *p == 0x7f)
            return "The value must not contain whitespace or control characters.";
    return NULL;
}

static const char *
validate_vpc(const char *v)
{
    const char *slash = strchr(v, '/');
    const char *detail = validate_token(v);
    if (detail != NULL)
        return detail;
    if (v[0] == '\0' || (slash != NULL && slash != v && slash[1] != '\0' && strchr(slash + 1, '/') == NULL))
        return NULL;
    return "Use namespace/name, or an empty value when unconfigured.";
}

/*
 * host[:port], as the helper's config.hostPort accepts it: no scheme, path, userinfo,
 * query or blanks; a bracketed IPv6 literal may have a port, and an unbracketed value
 * with more than one colon is a bare IPv6 host. A port is 1 to 65535 in decimal.
 */
static const char *
validate_authority(const char *v)
{
    const char *detail = validate_token(v);
    const char *port = NULL, *colon;
    size_t host_len = strlen(v);

    if (detail != NULL)
        return detail;
    if (v[0] == '\0')
        return NULL;
    if (strpbrk(v, "/@?#") != NULL)
        return "Use host[:port], with no scheme, path, user or query.";
    if (v[0] == '[')
    {
        const char *end = strchr(v, ']');
        if (end == NULL)
            return "An IPv6 address in brackets needs the closing bracket.";
        host_len = end - (v + 1);
        port = end + 1;
        if (*port == ':')
            port++;
    }
    else if ((colon = strchr(v, ':')) != NULL && strchr(colon + 1, ':') == NULL)
    {
        host_len = colon - v;
        port = colon + 1;
    }
    if (host_len == 0)
        return "The host is empty.";
    if (port != NULL && port[0] != '\0')
    {
        long n = 0;
        const char *p;
        for (p = port; *p; p++)
        {
            if (*p < '0' || *p > '9' || (n = n * 10 + (*p - '0')) > 65535)
                return "The port must be a number from 1 to 65535.";
        }
        if (n < 1)
            return "The port must be a number from 1 to 65535.";
    }
    return NULL;
}

const char *
pgc_validate_authority(const char *value)
{
    return validate_authority(value);
}

const char *
pgc_validate_vpc(const char *value)
{
    return validate_vpc(value);
}

/* The issuer must be an https URL (exact `iss` match in the helper); no blanks, query or fragment. */
static const char *
validate_issuer(const char *v)
{
    const char *detail = validate_token(v);
    if (detail != NULL)
        return detail;
    if (v[0] == '\0')
        return NULL;
    if (strncmp(v, "https://", 8) != 0 || v[8] == '\0' || v[8] == '/' || strpbrk(v, "?#@") != NULL || strlen(v) > 2048)
        return "Use an https URL such as https://auth.datum.net (no query, fragment or userinfo), or an empty value when unconfigured.";
    return NULL;
}

/* Letters, digits and . _ : - only, so that the value reads plainly in the status and log. */
static const char *
validate_instance(const char *v)
{
    if (strlen(v) > 63 || strspn(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._:-") != strlen(v))
        return "Use up to 63 letters, digits, dots, underscores, colons or hyphens.";
    return NULL;
}

static const char *
validate_audience(const char *v)
{
    if (strlen(v) > 1024)
        return "The audience is longer than 1024 bytes.";
    return validate_token(v);
}

static const char *
validate_claim(const char *v)
{
    return (v[0] == '\0' || strcmp(v, "email") == 0 || strcmp(v, "sub") == 0) ? NULL : "Use email or sub (empty means email).";
}

static const char *
validate_oauth_socket(const char *v)
{
    const char *detail = validate_path(v);
    if (detail != NULL)
        return detail;
    if (strlen(v) > PGC_OAUTH_SOCKET_MAX)
        return "A Unix socket path is limited to 107 bytes.";
    return NULL;
}

#define DEFINE_CHECK_HOOK(hook, validator) \
static bool \
hook(char **value, void **extra, GucSource source) \
{ \
    const char *detail = validator(*value); \
    if (detail == NULL) \
        return true; \
    GUC_check_errdetail("%s", detail); \
    return false; \
}
DEFINE_CHECK_HOOK(check_path, validate_path)
DEFINE_CHECK_HOOK(check_address, validate_address)
DEFINE_CHECK_HOOK(check_token, validate_token)
DEFINE_CHECK_HOOK(check_authority, validate_authority)
DEFINE_CHECK_HOOK(check_vpc, validate_vpc)
DEFINE_CHECK_HOOK(check_instance, validate_instance)
DEFINE_CHECK_HOOK(check_issuer, validate_issuer)
DEFINE_CHECK_HOOK(check_audience, validate_audience)
DEFINE_CHECK_HOOK(check_claim, validate_claim)
DEFINE_CHECK_HOOK(check_oauth_socket, validate_oauth_socket)

/*
 * Values from postgresql.conf, ALTER SYSTEM or -c reach a preloaded library as
 * placeholders. When the library defines the real variable, an invalid placeholder
 * value only draws a WARNING and the *default* silently takes its place (PostgreSQL
 * guc.c define_custom_variable). For a supervisor that would turn a typo in a limit
 * or the backend address into an unnoticed default, so validate the raw text first.
 */
typedef enum { SETTING_BOOL, SETTING_INT, SETTING_ENUM, SETTING_STRING } SettingKind;

static void
reject_invalid_setting(const char *name, SettingKind kind, int min, int max, int unit,
                       const struct config_enum_entry *options, const char *(*validator)(const char *))
{
    const char *raw = GetConfigOption(name, true, false);
    const char *detail = NULL;
    bool ok = true;

    if (raw == NULL)
        return;
    switch (kind)
    {
        case SETTING_BOOL:
        {
            bool b;
            ok = parse_bool(raw, &b);
            break;
        }
        case SETTING_INT:
        {
            int v;
            ok = parse_int(raw, &v, unit, NULL) && v >= min && v <= max;
            if (!ok)
                detail = psprintf("Valid values are %d to %d%s.", min, max, unit == GUC_UNIT_MS ? " milliseconds" : "");
            break;
        }
        case SETTING_ENUM:
        {
            const struct config_enum_entry *e;
            ok = false;
            for (e = options; e->name; e++)
                if (pg_strcasecmp(e->name, raw) == 0)
                    ok = true;
            break;
        }
        case SETTING_STRING:
            detail = validator(raw);
            ok = detail == NULL;
            break;
    }
    if (!ok)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE),
                        errmsg("invalid value for parameter \"%s\": \"%s\"", name, raw),
                        detail ? errdetail("%s", detail) : 0));
}

/*
 * OAuth cross-field rules. An issuer needs an audience (a value dedicated to this
 * database; see docs/configuration.md) and a usable socket path. The audience,
 * identity claim and CA file are meaningless without an issuer and are refused rather
 * than silently ignored. The socket may be set alone: the validator uses it, and
 * the helper may then be one the administrator runs (`oauth-serve`).
 */
static const char *
validate_oauth_config(void)
{
    static char message[MAXPGPATH + 200];
    char path[MAXPGPATH + 64];
    const char *problem = NULL;

    if (oauth_issuer[0] == '\0')
    {
        if (oauth_audience[0] != '\0' || oauth_identity_claim[0] != '\0' || oauth_ca_file[0] != '\0')
            return "pg_connect.oauth_audience, oauth_identity_claim and oauth_ca_file require pg_connect.oauth_issuer";
        return NULL;
    }
    if (oauth_audience[0] == '\0')
        return "pg_connect.oauth_audience must be set when pg_connect.oauth_issuer is set (use a value dedicated to this database)";
    if (!pgc_oauth_resolve_socket(oauth_socket, path, sizeof(path), &problem))
    {
        snprintf(message, sizeof(message), "pg_connect.oauth_socket: %s", problem);
        return message;
    }
    return NULL;
}

/*
 * The tunnel is set up in postgresql.conf (files mode) if any of these is set, and
 * otherwise with the SQL functions (sql mode).
 */
static bool
files_mode(void)
{
    return authority[0] != '\0' || vpc[0] != '\0' || key_file[0] != '\0' || grant_file[0] != '\0' || policy_file[0] != '\0';
}

static const char *
current_mode(void)
{
    return files_mode() ? "files" : "sql";
}

/* pg_connect.helper_path, or the helper installed next to the postgres executable. */
const char *
pgc_helper_path(void)
{
    static char path[MAXPGPATH];

    if (helper_path != NULL && helper_path[0] != '\0')
        return helper_path;
    pgc_strlcpy(path, my_exec_path, sizeof(path));
    get_parent_directory(path);
    join_path_components(path, path, "pg-connect-helper");
    return path;
}

/* Cross-field checks; NULL when the configuration is usable. */
static const char *
validate_config(void)
{
    if (!files_mode())
        return validate_oauth_config();
    if (authority[0] == '\0')
        return "pg_connect.authority must be set when the tunnel is set up in postgresql.conf";
    if (vpc[0] == '\0')
        return "pg_connect.vpc must be set (namespace/name) when the tunnel is set up in postgresql.conf";
    if (policy_file[0] != '/')
        return "pg_connect.policy_file must be an absolute path when the tunnel is set up in postgresql.conf";
    if ((key_file[0] != '\0') == (grant_file[0] != '\0'))
        return "exactly one of pg_connect.key_file and pg_connect.grant_file must be set when the tunnel is set up in postgresql.conf";
    return validate_oauth_config();
}

/* ---- Supervisor state -------------------------------------------------- */

static volatile sig_atomic_t stopping = false;
static volatile sig_atomic_t restart_requested = false;
static volatile sig_atomic_t reload_requested = false;
static pid_t helper = -1;
static bool helper_entered = false;
/* Exit 4 (session replaced): another client holds this credential. Restarting
 * would take the session back and flap forever, so the supervisor parks until
 * pg_reload_conf(), a SIGINT to the worker, or a server restart. */
static bool parked = false;
static bool restart_now = false;     /* start a helper now, with a fresh backoff */
static bool helper_ready = false;
static int helper_status = -1;
static int64 generation = 0;

/* The helper gets its settings over fd 4, never on its command line. Each message
 * holds the complete configuration. The first config_fixed bytes of the last one
 * sent hold what a running helper can't change; if they differ, it is restarted. */
static int helper_config = -1;
static StringInfoData config_sent;
static int config_fixed = 0;
/* The real directory of the policy file the running helper's Landlock rules let it read. */
static char config_policy_dir[MAXPGPATH] = "";
/*
 * The highest values sent to this helper. Lowering max_connections ends no session,
 * and the helper keeps its old settings if it can't load the policy that came with
 * new ones. It doesn't report that, so allow for the longest drain it may still use.
 */
static int drain_limit_ms = 0;
static int sessions_limit = 0;
static uint64 last_sequence, last_sample_ms;

/* The SQL setup (sql mode), as the supervisor last read it. */
static PgcSqlConfig sql_setup;
static MemoryContext sql_context = NULL;
/* A setup has been read since SQL mode began; until then, why not, if a read failed. */
static bool sql_loaded = false;
static const char *sql_problem = NULL;
static char sql_problem_detail[512];
/* The reader worker in flight, if any. */
static dsm_segment *reader_seg = NULL;
static shm_mq_handle *reader_mqh = NULL;
static BackgroundWorkerHandle *reader_handle = NULL;

/* A failed clock must not leave the supervisor waiting on a deadline forever. */
static int64
monotonic_ms_or_fatal(void)
{
    struct timespec now;
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0)
        ereport(FATAL, (errmsg("pg_connect monotonic clock failed: %m")));
    return (int64) now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

/* Stale packets dropped since the last accepted one (drain_helper_status). */
static int status_dropped = 0;

static void
clear_helper_status(void)
{
    if (helper_status >= 0)
        close(helper_status);
    helper_status = -1;
    helper_entered = helper_ready = false;
    publish_readiness(false);
    last_sequence = last_sample_ms = 0;
    status_dropped = 0;
}

/*
 * PGCS0002: 8-byte header then 36 LE u64 words (contract section 2). Returns the
 * name of the violated rule, or NULL. Never casts the wire to a C struct.
 */
static const char *
decode_packet(const unsigned char *packet, ssize_t length, uint64 *fields, uint64 now)
{
    int i, j;
    if (length != PGCS_LENGTH)
        return "bad_length";
    if (memcmp(packet, PGCS_HEADER, 8) != 0)
        return "bad_header";
    for (i = 0; i < PGCS_WORDS; i++)
    {
        fields[i] = 0;
        for (j = 0; j < 8; j++)
            fields[i] |= (uint64) packet[8 + i * 8 + j] << (j * 8);
    }
    if (fields[0] <= last_sequence)
        return "sequence_not_increasing";
    if (fields[1] < last_sample_ms)
        return "time_went_backwards";
    if (fields[1] > now)
        return "time_in_future";
    if (fields[2] > 4)
        return "state_out_of_range";
    if (fields[3] > 2)
        return "transport_out_of_range";
    if ((fields[3] == 0) != (fields[2] == 0 || fields[2] == 3 || fields[2] == 4))
        return "state_transport_mismatch";
    if (fields[10] > 1)
        return "bound_out_of_range";
    if (fields[10] == 0 && (fields[11] != 0 || fields[12] != 0))
        return "unbound_with_address";
    if (fields[10] == 1 && fields[11] == 0 && fields[12] == 0)
        return "bound_without_address";
    if (fields[13] > (uint64) sessions_limit)
        return "sessions_open_above_limit";
    for (i = 28; i <= 33; i++)
        if (fields[i] > (uint64) PG_INT64_MAX)
            return "resource_out_of_range";
    if ((fields[34] & ~(uint64) PGCS_SANDBOX_BITS) != 0)
        return "sandbox_out_of_range";
    if (fields[27] != 0 || fields[35] != 0)
        return "reserved_word_nonzero";
    /* Last: only a packet that is valid in every other way is dropped as stale. */
    if (now - fields[1] > STALE_MS)
        return "time_too_old";
    return NULL;
}

static const char *
publish_packet(const unsigned char *packet, ssize_t length, bool live)
{
    uint64 fields[PGCS_WORDS], now = monotonic_ms_or_zero();
    siginfo_t info;
    TimestampTz observed;
    const char *reason = decode_packet(packet, length, fields, now);

    if (reason != NULL)
        return reason;
    memset(&info, 0, sizeof(info));
    /* Accepted bytes from a child that is already dead are dropped, not an error. */
    if (!live || waitid(P_PID, helper, &info, WEXITED | WNOHANG | WNOWAIT) != 0 || info.si_pid != 0)
        return NULL;
    last_sequence = fields[0];
    last_sample_ms = fields[1];
    observed = GetCurrentTimestamp() - (int64) (now - fields[1]) * 1000;
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        memcpy(snapshot->fields, fields, sizeof(fields));
        snapshot->generation = generation;
        snapshot->observed = observed;
        snapshot->sampled = true;
        SpinLockRelease(&snapshot->mutex);
    }
    return NULL;
}

/* Bounded work even if a misconfigured executable floods the socket. No EOF
 * (including an empty datagram) conveys exec success or readiness. */
static void
drain_helper_status(bool live)
{
    int i;
    for (i = 0; helper_status >= 0 && i < 8; i++)
    {
        unsigned char message[PGCS_LENGTH];
        const char *reason = NULL;
        ssize_t n = recv(helper_status, message, sizeof(message), MSG_DONTWAIT | MSG_TRUNC);
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR))
            return;
        if (n == 1 && message[0] == 'S')
        {
            if (!helper_entered && !helper_ready)
            {
                helper_entered = true;
                elog(LOG, "pg_connect lifecycle event=helper_entered generation=%lld pid=%d", (long long) generation, (int) helper);
                continue;
            }
            reason = "duplicate_s";
        }
        else if (n == 1 && message[0] == 'R')
        {
            siginfo_t info;
            if (!helper_entered)
                reason = "r_without_s";
            else if (helper_ready)
                reason = "duplicate_r";
            else
            {
                memset(&info, 0, sizeof(info));
                /* Recheck after receiving, without reaping: queued readiness from
                 * an already-dead child cannot promote this generation. The main
                 * loop retains ownership of waitpid/exit decoding. */
                if (!live || waitid(P_PID, helper, &info, WEXITED | WNOHANG | WNOWAIT) != 0 || info.si_pid != 0)
                    continue;
                helper_ready = true;
                publish_readiness(true);
                elog(LOG, "pg_connect lifecycle event=listener_ready generation=%lld pid=%d", (long long) generation, (int) helper);
                continue;
            }
        }
        else if (n < 0)
            reason = "recv_error";
        else if (!helper_entered)
            reason = "packet_before_s";
        else
        {
            reason = publish_packet(message, n, live);
            if (reason == NULL)
            {
                if (status_dropped > 0)
                {
                    elog(LOG, "pg_connect lifecycle event=status_resumed generation=%lld pid=%d dropped=%d",
                         (long long) generation, (int) helper, status_dropped);
                    status_dropped = 0;
                }
                continue;
            }
            /*
             * A packet that is only too old was queued while this process could not
             * run (a stopped or starved supervisor, a frozen host). The helper did
             * nothing wrong: drop it and keep the channel, so the next fresh packet
             * counts (contract section 2).
             */
            if (strcmp(reason, "time_too_old") == 0)
            {
                if (status_dropped++ == 0)
                    elog(LOG, "pg_connect lifecycle event=status_dropped generation=%lld pid=%d reason=time_too_old",
                         (long long) generation, (int) helper);
                continue;
            }
        }
        elog(LOG, "pg_connect lifecycle event=status_unavailable generation=%lld pid=%d received_bytes=%zd reason=%s expected_status=S/R/" PGCS_HEADER "; check installed supervisor/helper compatibility and preceding helper stderr",
             (long long) generation, (int) helper, n, reason);
        clear_helper_status();
        /* The helper may still serve the tunnel; say why its state is unknown. */
        set_phasef(current_mode(), "running",
                   "The helper's status was rejected (%s), so readiness is unknown. "
                   "Check that the helper and the extension are the same version; see the server log.", reason);
    }
}

static const char *
exit_meaning(int code)
{
    switch (code)
    {
        case 0: return "clean_stop";
        case 1: return "setup_failure";
        case 2: return "bad_configuration";
        case 3: return "credential_revoked";
        case 4: return "session_replaced";
        case 5: return "netstack_died";
        case 6: return "sdk_client_ended";
    }
    return "unknown";
}

static void
log_helper_exit(int status)
{
    if (WIFEXITED(status))
        elog(WEXITSTATUS(status) == 2 ? WARNING : LOG,
             "pg_connect lifecycle event=helper_exit generation=%lld pid=%d exit_code=%d reason=%s ready_cleared=true",
             (long long) generation, (int) helper, WEXITSTATUS(status), exit_meaning(WEXITSTATUS(status)));
    else if (WIFSIGNALED(status))
        elog(LOG, "pg_connect lifecycle event=helper_exit generation=%lld pid=%d signal=%d core_dumped=%s ready_cleared=true",
             (long long) generation, (int) helper, WTERMSIG(status), WCOREDUMP(status) ? "true" : "false");
    else
        elog(LOG, "pg_connect lifecycle event=helper_exit generation=%lld pid=%d wait_status=%d ready_cleared=true",
             (long long) generation, (int) helper, status);
}

static void
handle_signal(SIGNAL_ARGS)
{
    int saved_errno = errno;
    if (postgres_signal_arg == SIGTERM)
        stopping = true;
    else if (postgres_signal_arg == SIGHUP)
        reload_requested = true;
    else if (postgres_signal_arg == SIGINT)
        restart_requested = true;
    SetLatch(MyLatch);
    errno = saved_errno;
}

static void
close_helper_config(void)
{
    if (helper_config >= 0)
        close(helper_config);
    helper_config = -1;
}

/*
 * TERM, wait drain_limit_ms + 2 s (contract section 3), then KILL; always reap. When
 * another helper takes over at once, INT asks for a drain of at most REPLACE_DRAIN_MS.
 */
#define REPLACE_DRAIN_MS 1000
static void
stop_helper_with(bool replace)
{
    clear_helper_status();
    if (helper > 0)
    {
        int status = 0;
        pid_t result = 0;
        int allowance = (replace ? Min(drain_limit_ms, REPLACE_DRAIN_MS) : drain_limit_ms) + 2000;
        int64 deadline = monotonic_ms_or_fatal() + (int64) allowance;
        elog(LOG, "pg_connect lifecycle event=helper_stopping generation=%lld pid=%d signal=%s timeout_ms=%d",
             (long long) generation, (int) helper, replace ? "INT" : "TERM", allowance);
        kill(helper, replace ? SIGINT : SIGTERM);
        for (;;)
        {
            result = waitpid(helper, &status, WNOHANG);
            if (result == helper || (result < 0 && errno == ECHILD))
                break;
            if (monotonic_ms_or_fatal() >= deadline)
                break;
            pg_usleep(10000L);
        }
        if (result == 0 || (result < 0 && errno != ECHILD))
        {
            elog(LOG, "pg_connect lifecycle event=helper_term_timeout generation=%lld pid=%d; sending SIGKILL",
                 (long long) generation, (int) helper);
            kill(helper, SIGKILL);
            do
                result = waitpid(helper, &status, 0);
            while (result < 0 && errno == EINTR);
        }
        if (result == helper)
        {
            log_helper_exit(status);
            elog(LOG, "pg_connect helper reaped on shutdown pid=%d", (int) helper);
        }
        else if (result < 0 && errno == ECHILD)
            elog(LOG, "pg_connect helper already absent on shutdown pid=%d", (int) helper);
        else
            elog(WARNING, "pg_connect could not reap helper pid=%d: %m", (int) helper);
        helper = -1;
    }
    close_helper_config();
}

static void
supervisor_exit(int code, Datum arg)
{
    stop_helper_with(false);
    if (reader_handle != NULL)
        TerminateBackgroundWorker(reader_handle);
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        snapshot->latch = NULL;
        snapshot->phase[0] = '\0';
        SpinLockRelease(&snapshot->mutex);
    }
}

/* Files the helper opens: absolute, regular, owned by us, < 64 KiB, optionally 0600. */
static bool
check_data_file(const char *event, const char *name, const char *path, bool private_mode)
{
    struct stat st;
    if (path[0] != '/' || lstat(path, &st) != 0 || !S_ISREG(st.st_mode) ||
        st.st_uid != geteuid() || st.st_size >= 65536 ||
        (private_mode && (st.st_mode & 0777) != 0600))
    {
        elog(LOG, "pg_connect lifecycle event=%s generation=%lld reason=bad_file file=%s; the file must be an absolute regular file (no symlink) owned by the postgres OS user, under 64 KiB%s",
             event, (long long) generation, name, private_mode ? ", mode 0600" : "");
        if (strcmp(event, "start_refused") == 0)
            set_phasef(current_mode(), "refused", "pg_connect.%s is not usable; see the server log", name);
        return false;
    }
    return true;
}

/* NULL, or why the helper must not run; *reason is the log word. */
static const char *
helper_problem(const char **reason)
{
    const char *path = pgc_helper_path();
    struct stat st;

    if (path[0] != '/' || stat(path, &st) != 0 ||
        !S_ISREG(st.st_mode) || (st.st_mode & 0022) != 0 ||
        (st.st_uid != 0 && st.st_uid != geteuid()) || access(path, X_OK) != 0)
    {
        *reason = "bad_helper";
        return "helper must be an absolute, administrator-owned executable without group/world write permission";
    }
    /* Credential-changing execs can clear the death signal on both OSes. */
    if ((st.st_mode & (S_ISUID | S_ISGID)) != 0)
    {
        *reason = "helper_setid";
        return "helper must not have set-ID bits";
    }
    /* Linux executable capabilities can also change credentials at exec. */
#if defined(__linux__)
    errno = 0;
    if (getxattr(path, "security.capability", NULL, 0) >= 0 ||
        (errno != ENODATA && errno != ENOTSUP))
    {
        *reason = "helper_capabilities";
        return "helper must have no file capabilities and readable capability metadata";
    }
#endif
    return NULL;
}

const char *
pgc_helper_problem(void)
{
    const char *reason;
    return helper_problem(&reason);
}

static bool
check_helper_executable(void)
{
    const char *reason;
    const char *problem = helper_problem(&reason);

    if (problem == NULL)
        return true;
    elog(LOG, "pg_connect lifecycle event=start_refused generation=%lld reason=%s; %s", (long long) generation, reason, problem);
    set_phasef(current_mode(), "refused", "%s: %s", pgc_helper_path(), problem);
    return false;
}

/* Every file the current settings name, before a helper that needs them starts. */
static bool
check_data_files(const char *event)
{
    return (!files_mode() || check_data_file(event, "policy_file", policy_file, false)) &&
        (ca_file[0] == '\0' || check_data_file(event, "ca_file", ca_file, false)) &&
        (key_file[0] == '\0' || check_data_file(event, "key_file", key_file, true)) &&
        (grant_file[0] == '\0' || check_data_file(event, "grant_file", grant_file, true)) &&
        (oauth_issuer[0] == '\0' || oauth_ca_file[0] == '\0' || check_data_file(event, "oauth_ca_file", oauth_ca_file, false));
}

/* ---- Helper configuration (contract section 1) ------------------------- */

/* Settings with an empty value are left out. */
static void
put_setting(StringInfo message, const char *name, const char *value)
{
    if (value[0] == '\0')
        return;
    appendBinaryStringInfo(message, name, strlen(name) + 1);
    appendBinaryStringInfo(message, value, strlen(value) + 1);
}

static void
put_number(StringInfo message, const char *name, int value)
{
    char text[16];
    snprintf(text, sizeof(text), "%d", value);
    put_setting(message, name, text);
}

/* Build the message for the current, validated settings. Returns the length of its
 * fixed part, see config_fixed. */
static int
build_config(StringInfo message)
{
    int fixed;
    bool files = files_mode();

    resetStringInfo(message);
    appendBinaryStringInfo(message, CONFIG_HEADER, strlen(CONFIG_HEADER));
    put_setting(message, "authority", files ? authority : sql_setup.authority);
    put_setting(message, "endpoint", endpoint);
    put_setting(message, "server-name", server_name);
    put_setting(message, "vpc", files ? vpc : sql_setup.vpc);
    put_setting(message, "ca-file", ca_file);
    if (files)
    {
        put_setting(message, "key-file", key_file);
        put_setting(message, "grant-file", grant_file);
    }
    else
        put_setting(message, "key", sql_setup.private_key);
    if (backend_address[0] != '\0')
        put_setting(message, "backend", backend_address);
    else
    {
        char address[32];
        snprintf(address, sizeof(address), "127.0.0.1:%d", PostPortNumber);
        put_setting(message, "backend", address);
    }
    put_number(message, "listen-port", listen_port);
    put_setting(message, "http", http_mode == 1 ? "h3" : http_mode == 2 ? "h2" : "auto");
    if (oauth_issuer[0] != '\0')
    {
        char path[MAXPGPATH + 64];
        const char *problem = NULL;

        /* validate_config() has already reported an unusable path. */
        if (!pgc_oauth_resolve_socket(oauth_socket, path, sizeof(path), &problem))
            path[0] = '\0';
        put_setting(message, "oauth-issuer", oauth_issuer);
        put_setting(message, "oauth-audience", oauth_audience);
        put_setting(message, "oauth-identity-claim", oauth_identity_claim);
        put_setting(message, "oauth-ca-file", oauth_ca_file);
        put_setting(message, "oauth-socket", path);
    }
    /* Only off is sent: a setting left out means its default, on (contract section 1). */
    if (!sandbox)
        put_setting(message, "sandbox", "off");
    fixed = message->len;
    if (files)
        put_setting(message, "policy", policy_file);
    else
        put_setting(message, "policy-text", sql_setup.policy);
    put_number(message, "max-connections", max_connections);
    put_number(message, "max-pending", max_pending);
    put_number(message, "max-connections-per-peer", max_connections_per_peer);
    put_number(message, "setup-timeout-ms", setup_timeout_ms);
    put_number(message, "drain-timeout-ms", drain_timeout_ms);
    put_number(message, "keepalive-ms", keepalive_ms);
    if (!files)
        put_setting(message, "require-tls", sql_setup.require_tls ? "on" : "off");
    return fixed;
}

/*
 * policy_dir finds the directory a sandboxed helper may read the policy file in,
 * as the helper does: the file's real path, then its directory. Empty when the
 * helper reads no policy file or isn't sandboxed. A reload that moves the file to
 * another directory needs a new helper, since Landlock keeps the old one out of it.
 */
static void
policy_dir(char *out, size_t size)
{
    char *real;

    out[0] = '\0';
    if (!files_mode() || !sandbox || policy_file == NULL || policy_file[0] == '\0')
        return;
    real = realpath(policy_file, NULL);
    pgc_strlcpy(out, real != NULL ? real : policy_file, size);
    free(real);
    get_parent_directory(out);
}

/*
 * The longest message the configuration socket carries whole. FreeBSD splits a
 * SOCK_SEQPACKET message longer than net.local.seqpacket.maxseqpacket (64 KiB by
 * default), and the helper would read the first part as the whole message.
 */
static size_t
config_limit(void)
{
#if defined(__FreeBSD__)
    unsigned long max;
    size_t len = sizeof(max);

    if (sysctlbyname("net.local.seqpacket.maxseqpacket", &max, &len, NULL, 0) == 0 &&
        max < CONFIG_MAX_BYTES)
        return max;
#endif
    return CONFIG_MAX_BYTES;
}

/* Whether a helper can be sent this message. Says why not if it can't. */
static bool
config_fits(const StringInfoData *message)
{
    size_t limit = config_limit();

    if ((size_t) message->len <= limit)
        return true;
    elog(WARNING, "pg_connect settings are %d bytes, more than the %zu bytes the helper's configuration socket carries; remove peer rules",
         message->len, limit);
    return false;
}

/* Never blocks. A message is queued whole or not at all. MSG_EOR ends the record:
 * without it FreeBSD joins messages that wait in the queue. */
static bool
send_config(int fd, const StringInfoData *message)
{
    ssize_t n;

    if (!config_fits(message))
    {
        errno = EMSGSIZE;
        return false;
    }
    do
        n = send(fd, message->data, message->len, MSG_DONTWAIT | MSG_NOSIGNAL | MSG_EOR);
    while (n < 0 && errno == EINTR);
    if (n >= 0 && n != message->len)
        errno = EMSGSIZE;
    if (n != message->len)
        return false;
    drain_limit_ms = Max(drain_limit_ms, drain_timeout_ms);
    sessions_limit = Max(sessions_limit, max_connections);
    return true;
}

/*
 * The settings may have changed under a running helper. Send it what it can apply
 * while sessions stay open; otherwise stop it, and the main loop starts another.
 * Settings that fail the worker's checks leave the running helper alone. The worker
 * doesn't read the files' contents; a bad key or CA file stops the new helper.
 */
static void
reconfigure_helper(void)
{
    StringInfoData next;
    const char *problem = validate_config();
    int fixed;
    bool same;
    bool sent;
    int send_errno;
    char dir[MAXPGPATH];

    if (problem != NULL)
    {
        elog(WARNING, "pg_connect lifecycle event=reload_refused generation=%lld reason=bad_config: %s; the helper keeps its settings",
             (long long) generation, problem);
        return;
    }
    initStringInfo(&next);
    fixed = build_config(&next);
    /* Before anything else: a new helper couldn't be sent these settings either. */
    if (!config_fits(&next))
    {
        elog(WARNING, "pg_connect lifecycle event=reload_refused generation=%lld reason=too_large; the helper keeps its settings",
             (long long) generation);
        pfree(next.data);
        return;
    }
    policy_dir(dir, sizeof(dir));
    same = fixed == config_fixed && memcmp(next.data, config_sent.data, fixed) == 0 &&
        strcmp(dir, config_policy_dir) == 0;
    /* In files mode the helper reads the policy file again; in SQL mode nothing changed. */
    if (same && !files_mode() && next.len == config_sent.len && memcmp(next.data, config_sent.data, next.len) == 0)
    {
        pfree(next.data);
        return;
    }
    if (!same)
    {
        pfree(next.data);
        if (!check_data_files("reload_refused"))
            return;
        elog(LOG, "pg_connect lifecycle event=reload_restart generation=%lld pid=%d; the new settings need a new helper, all tunnels disconnected",
             (long long) generation, (int) helper);
        stop_helper_with(true);
        return;
    }
    /* config_sent changes only once the helper has the message, so a refused reload is retried. */
    sent = send_config(helper_config, &next);
    send_errno = errno;
    if (sent)
    {
        resetStringInfo(&config_sent);
        appendBinaryStringInfo(&config_sent, next.data, next.len);
    }
    pfree(next.data);
    errno = send_errno;
    if (sent)
        elog(LOG, "pg_connect lifecycle event=reload_forwarded generation=%lld pid=%d", (long long) generation, (int) helper);
    else if (errno == EMSGSIZE)
        elog(WARNING, "pg_connect lifecycle event=reload_refused generation=%lld reason=too_large; the helper keeps its settings",
             (long long) generation);
    else if (errno != EPIPE && errno != ECONNRESET && errno != ECONNREFUSED)
    {
        /* A full queue: the helper no longer reads its settings. */
        elog(WARNING, "pg_connect could not send settings to the helper, restarting it: %m");
        stop_helper_with(true);
    }
    /* Otherwise the helper is gone. The main loop reaps it and starts another. */
}

static void
close_from_five(long max_fd)
{
    long fd;
#if defined(__linux__) && defined(SYS_close_range)
    /* A container nofile limit can be ~10^9; a close() loop would take minutes. */
    if (syscall(SYS_close_range, 5U, ~0U, 0) == 0)
        return;
#elif defined(__FreeBSD__)
    closefrom(5);
    return;
#endif
    for (fd = 5; fd < max_fd; fd++)
        close((int) fd);
}

static void
start_helper(void)
{
    pid_t parent = getpid();
    long max_fd = sysconf(_SC_OPEN_MAX);
    pid_t child;
    int channel[2], config[2];
    sigset_t blocked, oldmask;
    const char *path = pgc_helper_path();
    const char *const argv[] = {path, LAUNCH_NAME, "--status-fd", "3", "--config-fd", "4", NULL};
    const char *problem;
    int64 epoch;

    /* Clear A before any attempt to start B, including validation failures. */
    clear_helper_status();
    epoch = (int64) monotonic_ms_or_zero() * 1000;
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        if (epoch <= snapshot->generation)
            epoch = snapshot->generation + 1;
        snapshot->generation = epoch;
        SpinLockRelease(&snapshot->mutex);
    }
    generation = epoch;

    if ((problem = validate_config()) != NULL)
    {
        elog(LOG, "pg_connect lifecycle event=start_refused generation=%lld reason=bad_config: %s", (long long) generation, problem);
        set_phase(current_mode(), "refused", problem);
        return;
    }
    if (!check_helper_executable() || !check_data_files("start_refused"))
        return;
    if (max_fd < 0)
        ereport(FATAL, (errmsg("pg_connect cannot determine descriptor limit")));
    /* SOCK_DGRAM so every datagram is one message; the helper sets FD_CLOEXEC itself. */
    if (socketpair(AF_UNIX, SOCK_DGRAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, channel) != 0)
    {
        elog(LOG, "pg_connect could not create helper status channel: %m");
        return;
    }
    /* SOCK_SEQPACKET keeps message boundaries too, and reports the worker's end closing. */
    if (socketpair(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, config) != 0)
    {
        elog(LOG, "pg_connect could not create helper configuration channel: %m");
        close(channel[0]);
        close(channel[1]);
        return;
    }
    /* Queue the settings before the fork: the helper never waits for them. */
    drain_limit_ms = sessions_limit = 0;
    config_fixed = build_config(&config_sent);
    policy_dir(config_policy_dir, sizeof(config_policy_dir));
    if (!send_config(config[0], &config_sent))
    {
        elog(LOG, "pg_connect could not queue helper configuration: %m");
        goto fail;
    }
    /* Do not let an inherited PG signal handler run in the pre-exec child. */
    sigfillset(&blocked);
    if (sigprocmask(SIG_SETMASK, &blocked, &oldmask) != 0)
    {
        elog(LOG, "pg_connect could not block signals before fork: %m");
        goto fail;
    }
    child = fork();
    if (child != 0)
    {
        int fork_errno = errno;
        sigprocmask(SIG_SETMASK, &oldmask, NULL);
        errno = fork_errno;
    }
    if (child < 0)
    {
        elog(LOG, "pg_connect fork failed: %m");
        goto fail;
    }
    if (child == 0)
    {
        sigset_t empty;
        int fd, status_fd, config_fd;
        /* No PostgreSQL APIs in the child; exec replaces inherited mappings. */
        if (pg_connect_arm_parent_death(parent) != 0)
            _exit(125);
        /* Only fds 3 and 4 survive exec. Move both ends out of the way first, since
         * either may already be 3 or 4. dup2 clears CLOEXEC. */
        status_fd = fcntl(channel[1], F_DUPFD, 5);
        config_fd = fcntl(config[1], F_DUPFD, 5);
        if (status_fd < 0 || config_fd < 0 || dup2(status_fd, 3) != 3 || dup2(config_fd, 4) != 4)
            _exit(126);
        close_from_five(max_fd);
        /* Reset all inherited handlers before unblocking signals. */
        for (fd = 1; fd < NSIG; fd++)
            if (fd != SIGKILL && fd != SIGSTOP)
                signal(fd, SIG_DFL);
        close(STDIN_FILENO);
        if (open("/dev/null", O_RDONLY) != STDIN_FILENO)
            _exit(126);
        sigemptyset(&empty);
        sigprocmask(SIG_SETMASK, &empty, NULL);
        execv(path, (char *const *) argv);
        _exit(127);
    }
    close(channel[1]);
    close(config[1]);
    helper_status = channel[0];
    helper_config = config[0];
    helper = child;
    set_phase(current_mode(), "running", NULL);
    elog(LOG, "pg_connect lifecycle event=child_forked generation=%lld pid=%d", (long long) generation, (int) helper);
    return;

fail:
    close(channel[0]);
    close(channel[1]);
    close(config[0]);
    close(config[1]);
}

/* ---- SQL setup (sql mode) --------------------------------------------- */

/*
 * The detail for idle_reason() when it has to be formatted. A static buffer, because the
 * supervisor asks every 200 ms for as long as the tunnel stays idle.
 */
static char idle_detail[512];

/*
 * "held" when pg_connect.autostart keeps a started tunnel from starting by itself on
 * this server, with *detail saying why; NULL when it may start. Connect gives the
 * session to the newest client with the key, so a restored copy that started by
 * itself would take the tunnel from the server it was copied from.
 *
 * Each test reads what pg_connect_start() recorded in this setup, so that starting one
 * setup never lets another start, such as a saved database renamed into its place.
 */
static const char *
held_reason(const char **detail)
{
    if (autostart == AUTOSTART_ALWAYS)
        return NULL;
    if (autostart == AUTOSTART_OFF)
    {
        if (sql_setup.started_boot != 0 && sql_setup.started_boot == pgc_boot())
            return NULL;
        *detail = "pg_connect.autostart is off. Run pg_connect_start() after each server start.";
        return "held";
    }
    if (pgc_instance[0] != '\0')
    {
        if (strcmp(sql_setup.started_instance, pgc_instance) == 0)
            return NULL;
        snprintf(idle_detail, sizeof(idle_detail),
                 "pg_connect_start() last ran with pg_connect.instance '%s', and this server has '%s'. "
                 "Run pg_connect_start() to move the tunnel to this server.",
                 sql_setup.started_instance, pgc_instance);
        *detail = idle_detail;
        return "held";
    }
    if (sql_setup.started_timeline != 0 && sql_setup.started_timeline == sql_setup.timeline)
        return NULL;
    snprintf(idle_detail, sizeof(idle_detail),
             "pg_connect_start() last ran on timeline %u, and this server is on timeline %u, "
             "as after a promotion or a restore. Run pg_connect_start() to move the tunnel to this server.",
             sql_setup.started_timeline, sql_setup.timeline);
    *detail = idle_detail;
    return "held";
}

/* Show why the tunnel is idle, and log it once when the tunnel is held. */
static void
show_idle(const char *idle, const char *detail)
{
    static char logged[512];

    if (strcmp(idle, "held") != 0)
        logged[0] = '\0';
    else if (strcmp(logged, detail) != 0)
    {
        pgc_strlcpy(logged, detail, sizeof(logged));
        ereport(LOG, (errmsg("pg_connect lifecycle event=held autostart=%s", autostart_options[autostart].name),
                      errdetail("%s", detail)));
    }
    set_phase("sql", idle, detail);
}

/* NULL when a helper should run; otherwise the phase, with *detail saying why. */
static const char *
idle_reason(const char **detail)
{
    *detail = NULL;
    if (files_mode())
        return NULL;
    if (!sql_loaded)
    {
        if (sql_problem == NULL)
            return "reading";
        *detail = sql_problem_detail;
        return sql_problem;
    }
    if (!sql_setup.installed)
    {
        snprintf(idle_detail, sizeof(idle_detail), "Run CREATE EXTENSION pg_connect in database \"%s\".", pgc_database);
        *detail = idle_detail;
        return "not_installed";
    }
    if (sql_setup.private_key[0] == '\0')
    {
        *detail = "Run pg_connect_public_key(), and register the key with Datum Connect.";
        return "not_configured";
    }
    if (sql_setup.authority[0] == '\0' || sql_setup.vpc[0] == '\0')
    {
        *detail = "Run pg_connect_configure() with the values from registration.";
        return "not_configured";
    }
    if (!sql_setup.started)
    {
        *detail = "Run pg_connect_start().";
        return "stopped";
    }
    return held_reason(detail);
}

static void
forget_sql_setup(void)
{
    if (sql_context != NULL)
        MemoryContextDelete(sql_context);
    sql_context = NULL;
    memset(&sql_setup, 0, sizeof(sql_setup));
    sql_setup.authority = sql_setup.vpc = sql_setup.private_key = sql_setup.policy = sql_setup.started_instance = "";
    sql_loaded = false;
}

/*
 * Start a reader worker for the SQL setup. Returns false, with the reason in *detail,
 * when it can't start; the supervisor tries again later.
 */
static bool
start_reader(const char **detail)
{
    Size size = MAXALIGN(sizeof(PgcReaderShared)) + PGC_READER_QUEUE;
    MemoryContext context = CurrentMemoryContext;
    dsm_segment *volatile seg = NULL;
    volatile bool started = false;

    /*
     * dsm_create() raises an ERROR when the system is out of shared memory. Catch it:
     * an uncaught ERROR would end the supervisor, and the helper with it.
     */
    PG_TRY();
    {
        PgcReaderShared *shared;
        shm_mq *mq;
        BackgroundWorker worker;
        BackgroundWorkerHandle *handle;

        seg = dsm_create(size, DSM_CREATE_NULL_IF_MAXSEGMENTS);
        if (seg == NULL)
            *detail = "No dynamic shared memory segment is free.";
        else
        {
            shared = dsm_segment_address(seg);
            memset(shared, 0, sizeof(PgcReaderShared));
            mq = shm_mq_create((char *) shared + MAXALIGN(sizeof(PgcReaderShared)), PGC_READER_QUEUE);
            shm_mq_set_receiver(mq, MyProc);

            memset(&worker, 0, sizeof(worker));
            worker.bgw_flags = BGWORKER_SHMEM_ACCESS | BGWORKER_BACKEND_DATABASE_CONNECTION;
            worker.bgw_start_time = BgWorkerStart_RecoveryFinished;
            worker.bgw_restart_time = BGW_NEVER_RESTART;
            snprintf(worker.bgw_name, BGW_MAXLEN, "pg_connect reader");
            snprintf(worker.bgw_type, BGW_MAXLEN, "pg_connect reader");
            snprintf(worker.bgw_library_name, MAXPGPATH, "pg_connect");
            snprintf(worker.bgw_function_name, BGW_MAXLEN, "pg_connect_reader_main");
            worker.bgw_main_arg = UInt32GetDatum(dsm_segment_handle(seg));
            worker.bgw_notify_pid = MyProcPid;
            if (!RegisterDynamicBackgroundWorker(&worker, &handle))
                *detail = "No background worker slot is free. Raise max_worker_processes.";
            else
            {
                reader_seg = seg;
                reader_handle = handle;
                reader_mqh = shm_mq_attach(mq, seg, handle);
                started = true;
            }
        }
    }
    PG_CATCH();
    {
        MemoryContextSwitchTo(context);
        EmitErrorReport();
        FlushErrorState();
        *detail = "Could not set up shared memory for a reader; see the server log.";
    }
    PG_END_TRY();
    if (!started && seg != NULL && reader_seg != seg)
        dsm_detach(seg);
    return started;
}

static void
end_reader(void)
{
    if (reader_mqh != NULL)
        shm_mq_detach(reader_mqh);
    if (reader_seg != NULL)
        dsm_detach(reader_seg);
    if (reader_handle != NULL)
        pfree(reader_handle);
    reader_mqh = NULL;
    reader_seg = NULL;
    reader_handle = NULL;
}

/*
 * After a failed read: log it, and read again after *delay seconds, doubling up to 30.
 * A setup already read stays, and the helper runs on it. Returns true when there is
 * none, so that the caller applies the failure as the reason to stay idle.
 */
static bool
read_failure(int64 *next_read, unsigned int *delay)
{
    elog(LOG, "pg_connect could not read its setup: %s; retry in %u seconds", sql_problem_detail, *delay);
    *next_read = monotonic_ms_or_fatal() + (int64) *delay * 1000;
    *delay = Min(*delay * 2, 30);
    if (!sql_loaded)
    {
        sql_problem = "read_failed";
        return true;
    }
    set_phase("sql", helper > 0 ? "running" : "retrying", sql_problem_detail);
    return false;
}

typedef enum
{
    READ_WAITING,               /* the reader is still at work */
    READ_DONE,                  /* sql_setup holds what it read */
    READ_BUSY,                  /* a table was locked: read again soon */
    READ_NO_DATABASE,           /* pg_connect.database doesn't exist */
    READ_FAILED                 /* see sql_problem_detail; read again later */
} ReadResult;

/* Collect the reader's result, if it has finished. */
static ReadResult
collect_reader(void)
{
    Size length;
    void *data;
    shm_mq_result result = shm_mq_receive(reader_mqh, &length, &data, true);
    PgcReaderShared *shared = dsm_segment_address(reader_seg);
    ReadResult outcome;

    if (result == SHM_MQ_WOULD_BLOCK)
        return READ_WAITING;
    if (result == SHM_MQ_SUCCESS)
    {
        MemoryContext next = AllocSetContextCreate(TopMemoryContext, "pg_connect setup", ALLOCSET_SMALL_SIZES);
        MemoryContext previous = MemoryContextSwitchTo(next);
        PgcSqlConfig read;
        int parsed = pgc_sql_parse(data, length, &read);

        MemoryContextSwitchTo(previous);
        explicit_bzero(data, length);
        if (parsed == 1)
        {
            if (sql_context != NULL)
                MemoryContextDelete(sql_context);
            sql_context = next;
            sql_setup = read;
            sql_loaded = true;
            sql_problem = NULL;
            outcome = READ_DONE;
        }
        else
        {
            MemoryContextDelete(next);
            if (parsed == 0)
                outcome = READ_BUSY;
            else
            {
                snprintf(sql_problem_detail, sizeof(sql_problem_detail), "The reader sent a setup that doesn't parse.");
                outcome = READ_FAILED;
            }
        }
    }
    else if (shared->sqlerrcode == ERRCODE_UNDEFINED_DATABASE)
    {
        snprintf(sql_problem_detail, sizeof(sql_problem_detail),
                 "Database \"%s\" does not exist. Create it and run CREATE EXTENSION pg_connect there, or set pg_connect.database.",
                 pgc_database);
        outcome = READ_NO_DATABASE;
    }
    else
    {
        char code[32];

        snprintf(code, sizeof(code), "SQLSTATE %s", unpack_sql_state(shared->sqlerrcode));
        snprintf(sql_problem_detail, sizeof(sql_problem_detail), "Could not read the setup from database \"%s\": %s",
                 pgc_database, shared->sqlerrcode == 0 ? "the reader stopped; see the server log" :
                 shared->message[0] != '\0' ? shared->message : code);
        outcome = READ_FAILED;
    }
    end_reader();
    return outcome;
}

/*
 * Make the helper match the settings: stop it, send it the new ones, or let the main
 * loop start one. unpark lets a parked supervisor start again.
 */
static void
apply_settings(bool unpark)
{
    const char *detail;
    const char *idle = idle_reason(&detail);

    if (idle != NULL)
    {
        if (helper > 0)
        {
            elog(LOG, "pg_connect lifecycle event=tunnel_stopping generation=%lld reason=%s", (long long) generation, idle);
            stop_helper_with(false);
        }
        parked = false;
        show_idle(idle, detail);
        return;
    }
    if (helper > 0)
        reconfigure_helper();
    if (helper < 0 && (unpark || !parked))
    {
        /* Parked, waiting to retry, or just stopped: start with the new settings now. */
        if (parked)
            elog(LOG, "pg_connect lifecycle event=unparked");
        parked = false;
        restart_now = true;
    }
}

/* ---- Registration ------------------------------------------------------ */

void
_PG_init(void)
{
    BackgroundWorker worker;
    const char *problem;
    if (!process_shared_preload_libraries_in_progress)
        return;
    reject_invalid_setting("pg_connect.enabled", SETTING_BOOL, 0, 0, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.helper_path", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.authority", SETTING_STRING, 0, 0, 0, NULL, validate_authority);
    reject_invalid_setting("pg_connect.endpoint", SETTING_STRING, 0, 0, 0, NULL, validate_token);
    reject_invalid_setting("pg_connect.server_name", SETTING_STRING, 0, 0, 0, NULL, validate_token);
    reject_invalid_setting("pg_connect.vpc", SETTING_STRING, 0, 0, 0, NULL, validate_vpc);
    reject_invalid_setting("pg_connect.ca_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.key_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.grant_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.policy_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.backend_address", SETTING_STRING, 0, 0, 0, NULL, validate_address);
    reject_invalid_setting("pg_connect.listen_port", SETTING_INT, 1, 65535, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.http", SETTING_ENUM, 0, 0, 0, http_options, NULL);
    reject_invalid_setting("pg_connect.max_connections", SETTING_INT, 1, 1024, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.max_pending", SETTING_INT, 1, 1024, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.max_connections_per_peer", SETTING_INT, 1, 1024, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.setup_timeout_ms", SETTING_INT, 1, 120000, GUC_UNIT_MS, NULL, NULL);
    reject_invalid_setting("pg_connect.drain_timeout_ms", SETTING_INT, 1, 120000, GUC_UNIT_MS, NULL, NULL);
    reject_invalid_setting("pg_connect.keepalive_ms", SETTING_INT, 1000, 120000, GUC_UNIT_MS, NULL, NULL);
    reject_invalid_setting("pg_connect.sandbox", SETTING_BOOL, 0, 0, 0, NULL, NULL);
    reject_invalid_setting("pg_connect.oauth_issuer", SETTING_STRING, 0, 0, 0, NULL, validate_issuer);
    reject_invalid_setting("pg_connect.oauth_audience", SETTING_STRING, 0, 0, 0, NULL, validate_audience);
    reject_invalid_setting("pg_connect.oauth_identity_claim", SETTING_STRING, 0, 0, 0, NULL, validate_claim);
    reject_invalid_setting("pg_connect.oauth_ca_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.oauth_socket", SETTING_STRING, 0, 0, 0, NULL, validate_oauth_socket);
    reject_invalid_setting("pg_connect.oauth_timeout_ms", SETTING_INT, PGC_OAUTH_TIMEOUT_MIN_MS, PGC_OAUTH_TIMEOUT_MAX_MS, GUC_UNIT_MS, NULL, NULL);
    DefineCustomBoolVariable("pg_connect.enabled", "Run the pg-connect helper under a supervisor.",
                             NULL, &enabled, true, PGC_POSTMASTER, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomStringVariable("pg_connect.database", "Database whose pg_connect tables hold the SQL setup.",
                               NULL, &pgc_database, "postgres", PGC_POSTMASTER, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomEnumVariable("pg_connect.autostart", "When the tunnel set up with SQL starts by itself: same_server, always or off.",
                             NULL, &autostart, AUTOSTART_SAME_SERVER, autostart_options, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomStringVariable("pg_connect.instance", "Names this server for pg_connect.autostart = same_server; empty means the timeline decides.",
                               NULL, &pgc_instance, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_instance, NULL, NULL);
    DefineCustomStringVariable("pg_connect.helper_path", "Absolute administrator-installed pg-connect-helper executable; empty means pg-connect-helper next to postgres.",
                               NULL, &helper_path, "", PGC_POSTMASTER, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.authority", "Provider :authority (host[:port]) of the Datum Connect gateway.",
                               NULL, &authority, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_authority, NULL, NULL);
    DefineCustomStringVariable("pg_connect.endpoint", "Dial address if different from the authority; empty means the authority.",
                               NULL, &endpoint, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_token, NULL, NULL);
    DefineCustomStringVariable("pg_connect.server_name", "TLS name to verify on the provider's certificate; empty means the authority's host.",
                               NULL, &server_name, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_token, NULL, NULL);
    DefineCustomStringVariable("pg_connect.vpc", "gVPC as namespace/name.",
                               NULL, &vpc, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_vpc, NULL, NULL);
    DefineCustomStringVariable("pg_connect.ca_file", "Absolute CA bundle path; empty means system roots.",
                               NULL, &ca_file, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.key_file", "Absolute path of the Ed25519 seed that signs dck1; exclusive with grant_file.",
                               NULL, &key_file, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.grant_file", "Absolute path of the bearer grant JSON; exclusive with key_file.",
                               NULL, &grant_file, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.policy_file", "Absolute administrator-owned admission policy file.",
                               NULL, &policy_file, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.backend_address", "Local PostgreSQL TCP target (IPv4 loopback host:port); empty means 127.0.0.1 and the server's port.",
                               NULL, &backend_address, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_address, NULL, NULL);
    DefineCustomIntVariable("pg_connect.listen_port", "TCP port the helper listens on at the gVPC address.",
                            NULL, &listen_port, 5432, 1, 65535, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomEnumVariable("pg_connect.http", "Tunnel HTTP version policy: auto, h3 or h2.",
                             NULL, &http_mode, 0, http_options, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.max_connections", "Maximum open sessions.",
                            NULL, &max_connections, 64, 1, 1024, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.max_pending", "Maximum backend dials in progress.",
                            NULL, &max_pending, 16, 1, 1024, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.max_connections_per_peer", "Maximum open sessions per policy rule.",
                            NULL, &max_connections_per_peer, 8, 1, 1024, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.setup_timeout_ms", "Backend dial deadline in milliseconds.",
                            NULL, &setup_timeout_ms, 10000, 1, 120000, PGC_SIGHUP, GUC_SUPERUSER_ONLY | GUC_UNIT_MS, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.drain_timeout_ms", "Session drain on SIGTERM in milliseconds; the supervisor waits this plus 2 s before SIGKILL.",
                            NULL, &drain_timeout_ms, 10000, 1, 120000, PGC_SIGHUP, GUC_SUPERUSER_ONLY | GUC_UNIT_MS, NULL, NULL, NULL);
    DefineCustomIntVariable("pg_connect.keepalive_ms", "TCP keepalive interval for tunnel and backend sockets in milliseconds.",
                            NULL, &keepalive_ms, 5000, 1000, 120000, PGC_SIGHUP, GUC_SUPERUSER_ONLY | GUC_UNIT_MS, NULL, NULL, NULL);
    DefineCustomBoolVariable("pg_connect.sandbox", "Confine the helper with seccomp, Landlock and no new privileges where the kernel offers them; a change starts a new helper.",
                             NULL, &sandbox, true, PGC_SIGHUP, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomStringVariable("pg_connect.oauth_issuer", "OAuth issuer (https URL, exact iss) accepted by the pg_connect_oauth validator; empty disables the helper's verifier.",
                               NULL, &oauth_issuer, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_issuer, NULL, NULL);
    DefineCustomStringVariable("pg_connect.oauth_audience", "Audience (aud) the OAuth token must carry; use a value dedicated to this database.",
                               NULL, &oauth_audience, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_audience, NULL, NULL);
    DefineCustomStringVariable("pg_connect.oauth_identity_claim", "Token claim used as the authenticated identity: email (default) or sub.",
                               NULL, &oauth_identity_claim, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_claim, NULL, NULL);
    DefineCustomStringVariable("pg_connect.oauth_ca_file", "Absolute CA bundle for the OAuth issuer's TLS (tests and private issuers); empty means system roots.",
                               NULL, &oauth_ca_file, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.oauth_socket", "Unix socket of the helper's OAuth verifier; empty means $PGDATA/pg_connect_oauth.sock (107 bytes at most).",
                               NULL, &oauth_socket, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_oauth_socket, NULL, NULL);
    DefineCustomIntVariable("pg_connect.oauth_timeout_ms", "Deadline for the validator's exchange with the helper in milliseconds; it fails closed when exceeded.",
                            NULL, &oauth_timeout_ms, PGC_OAUTH_TIMEOUT_DEFAULT_MS, PGC_OAUTH_TIMEOUT_MIN_MS, PGC_OAUTH_TIMEOUT_MAX_MS,
                            PGC_SIGHUP, GUC_SUPERUSER_ONLY | GUC_UNIT_MS, NULL, NULL, NULL);
    MarkGUCPrefixReserved("pg_connect");

    previous_request_hook = shmem_request_hook;
    shmem_request_hook = snapshot_request;
    previous_startup_hook = shmem_startup_hook;
    shmem_startup_hook = snapshot_startup;
    pgc_sql_init();
    if (!enabled)
        return;
    /*
     * pg_upgrade starts both servers with -b. A helper started then would join the
     * network with the device key and take the tunnel from the server in service.
     */
    if (IsBinaryUpgrade)
    {
        elog(LOG, "pg_connect lifecycle event=start_skipped reason=binary_upgrade");
        return;
    }
    /* A misconfiguration is refused at server start rather than retried forever. */
    if ((problem = validate_config()) != NULL)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("%s", problem)));

    memset(&worker, 0, sizeof(worker));
    /* It connects to pg_connect.database when the setup is in SQL. */
    /* No database connection: a reader worker reads the SQL setup. */
    worker.bgw_flags = BGWORKER_SHMEM_ACCESS;
    worker.bgw_start_time = BgWorkerStart_RecoveryFinished;
    worker.bgw_restart_time = 1;
    snprintf(worker.bgw_name, BGW_MAXLEN, "pg_connect supervisor");
    snprintf(worker.bgw_type, BGW_MAXLEN, "pg_connect");
    snprintf(worker.bgw_library_name, MAXPGPATH, "pg_connect");
    snprintf(worker.bgw_function_name, BGW_MAXLEN, "pg_connect_main");
    RegisterBackgroundWorker(&worker);
}

void
pg_connect_main(Datum arg)
{
    unsigned int delay = 1;
    uint32 supervisor_wait_event = PG_WAIT_EXTENSION;
    int64 next_start = 0;
    int64 started = 0;
    bool sql_dirty = true;
    bool read_failed = false;
    int64 next_read = 0;
    unsigned int read_delay = 1;
    bool unpark = false;
    uint64 seen_changes = 0, seen_starts = 0;
    /* Register in the worker, after PostgreSQL shared-memory initialization.
     * PG15/16 have no public custom wait-event API. */
#if PG_VERSION_NUM >= 170000
    supervisor_wait_event = WaitEventExtensionNew("PgConnectSupervisorMain");
#endif
    MemoryContextSwitchTo(TopMemoryContext);
    initStringInfo(&config_sent);
    memset(&sql_setup, 0, sizeof(sql_setup));
    sql_setup.authority = sql_setup.vpc = sql_setup.private_key = sql_setup.policy = sql_setup.started_instance = "";
    publish_readiness(false);
    pqsignal(SIGTERM, handle_signal);
    pqsignal(SIGINT, handle_signal);
    pqsignal(SIGHUP, handle_signal);
    /* Reap only our own child in the main loop. */
#if PG_VERSION_NUM >= 190000
    pqsignal(SIGCHLD, PG_SIG_DFL);
#else
    pqsignal(SIGCHLD, SIG_DFL);
#endif
    before_shmem_exit(supervisor_exit, (Datum) 0);
    if (snapshot != NULL)
    {
        SpinLockAcquire(&snapshot->mutex);
        snapshot->latch = MyLatch;
        seen_changes = snapshot->changes;
        seen_starts = snapshot->starts;
        SpinLockRelease(&snapshot->mutex);
    }
    set_phase(current_mode(), files_mode() ? "running" : "reading", NULL);
    BackgroundWorkerUnblockSignals();
    elog(LOG, "pg_connect started pid=%d", MyProcPid);
    while (!stopping)
    {
        int status;
        bool changed = false;

        ResetLatch(MyLatch);
        if (reload_requested)
        {
            reload_requested = false;
            ProcessConfigFile(PGC_SIGHUP);
            changed = unpark = true;
            /* A reload also reads the SQL setup again, at once. */
            sql_dirty = true;
            next_read = 0;
        }
        if (reader_mqh != NULL)
        {
            ReadResult result = collect_reader();

            if (result != READ_WAITING && files_mode())
            {
                /* Files mode returned while the reader was at work: drop what it read. */
                forget_sql_setup();
                sql_problem = NULL;
            }
            else
            {
                switch (result)
                {
                    case READ_WAITING:
                        break;
                    case READ_DONE:
                        if (read_failed && helper > 0)
                            set_phase("sql", "running", NULL);  /* drop the failure from the status */
                        changed = true;
                        read_failed = false;
                        read_delay = 1;
                        break;
                    case READ_BUSY:
                        /* A writer holds a table: read again shortly. */
                        sql_dirty = true;
                        next_read = monotonic_ms_or_fatal() + 200;
                        break;
                    case READ_NO_DATABASE:
                        /* Wait for CREATE DATABASE, CREATE EXTENSION or a reload to wake us. */
                        elog(LOG, "pg_connect lifecycle event=no_database database=\"%s\"", pgc_database);
                        forget_sql_setup();
                        sql_problem = "no_database";
                        changed = true;
                        read_failed = false;
                        read_delay = 1;
                        break;
                    case READ_FAILED:
                        sql_dirty = read_failed = true;
                        if (read_failure(&next_read, &read_delay))
                            changed = true;
                        break;
                }
            }
        }
        if (!files_mode())
        {
            uint64 changes = seen_changes, starts = seen_starts;

            if (snapshot != NULL)
            {
                SpinLockAcquire(&snapshot->mutex);
                changes = snapshot->changes;
                starts = snapshot->starts;
                SpinLockRelease(&snapshot->mutex);
            }
            if (changes != seen_changes)
            {
                /* A new change is read at once, even while a failed read waits to retry. */
                sql_dirty = true;
                next_read = 0;
            }
            if (starts != seen_starts)
                unpark = true;
            seen_changes = changes;
            seen_starts = starts;
            if (sql_dirty && reader_mqh == NULL && monotonic_ms_or_fatal() >= next_read)
            {
                const char *why;

                if (start_reader(&why))
                    sql_dirty = false;
                else
                {
                    snprintf(sql_problem_detail, sizeof(sql_problem_detail), "Could not start a reader: %s", why);
                    read_failed = true;
                    if (read_failure(&next_read, &read_delay))
                        changed = true;
                }
            }
        }
        else if (changed && (sql_loaded || sql_problem != NULL))
        {
            /* Back to files mode: forget the SQL setup, and read it again on return. */
            forget_sql_setup();
            sql_problem = NULL;
            sql_dirty = true;
            read_failed = false;
            next_read = 0;
            read_delay = 1;
        }
        /* A pg_connect_start() unparks when its change has been read. */
        if (changed)
        {
            apply_settings(unpark);
            unpark = false;
        }
        if (restart_now)
        {
            restart_now = false;
            next_start = 0;
            delay = 1;
        }
        if (restart_requested)
        {
            restart_requested = false;
            elog(LOG, "pg_connect administrator requested helper restart; all tunnels disconnected");
            stop_helper_with(true);
            parked = false;
            next_start = 0;
            delay = 1;
        }
        if (helper > 0)
        {
            pid_t reaped = waitpid(helper, &status, WNOHANG);
            if (reaped == helper)
            {
                /* Keep startup evidence from a fast-failing exec, but never
                 * promote queued readiness after the child has exited. */
                drain_helper_status(false);
                /* Missing S is not proof of a version mismatch: exec, loader,
                 * signal or status-channel failure can also precede entry. */
                if (helper_status >= 0 && !helper_entered)
                    elog(LOG, "pg_connect lifecycle event=helper_startup_unconfirmed generation=%lld pid=%d expected_launch=" LAUNCH_NAME " expected_status=S/R/" PGCS_HEADER "; check installed supervisor/helper compatibility and preceding helper stderr", (long long) generation, (int) helper);
                clear_helper_status();
                close_helper_config();
                log_helper_exit(status);
                helper = -1;
                if (WIFEXITED(status) && WEXITSTATUS(status) == 4)
                {
                    parked = true;
                    set_phase(current_mode(), "parked", files_mode() ?
                              "Another client took over the session. Stop it, then run pg_reload_conf()." :
                              "Another client took over the session. Stop it, then run pg_connect_start().");
                    ereport(WARNING,
                            (errmsg("pg_connect lifecycle event=parked reason=session_replaced generation=%lld", (long long) generation),
                             errdetail("Another client connected with the same credential and took over the session."),
                             files_mode() ? errhint("Stop the other client, then run pg_reload_conf() or restart the server to resume.") :
                             errhint("Stop the other client, then run pg_connect_start() or restart the server to resume.")));
                    continue;
                }
                if (monotonic_ms_or_fatal() - started >= 60000)
                    delay = 1;
                next_start = monotonic_ms_or_fatal() + (int64) delay * 1000;
                if (WIFEXITED(status) && WEXITSTATUS(status) == 3 && !files_mode() && sql_setup.key_pending)
                    set_phase(current_mode(), "retrying",
                              "The helper exited with code 3 (credential_revoked): the gateway refused the device key. "
                              "pg_connect_rotate_key() made a new key that isn't in use yet; if you registered it, "
                              "run pg_connect_rotate_key(true) to switch to it.");
                else if (WIFEXITED(status))
                    set_phasef(current_mode(), "retrying", "The helper exited with code %d (%s); see the server log.",
                               WEXITSTATUS(status), exit_meaning(WEXITSTATUS(status)));
                else
                    set_phase(current_mode(), "retrying", "The helper stopped; see the server log.");
                elog(LOG, "pg_connect retry in %u seconds", delay);
                delay = Min(delay * 2, 30);
            }
            else if (reaped == 0)
                drain_helper_status(true);
            else if (errno != EINTR)
            {
                clear_helper_status();
                close_helper_config();
                elog(LOG, "pg_connect lifecycle event=helper_wait_failed generation=%lld pid=%d: %m", (long long) generation, (int) helper);
                helper = -1;
                next_start = monotonic_ms_or_fatal() + (int64) delay * 1000;
            }
        }
        if (!stopping && !parked && helper < 0 && (files_mode() || (sql_loaded && reader_mqh == NULL && (!sql_dirty || read_failed))) &&
            monotonic_ms_or_fatal() >= next_start)
        {
            const char *detail;
            const char *idle = idle_reason(&detail);

            if (idle != NULL)
                show_idle(idle, detail);
            else
            {
                start_helper();
                started = monotonic_ms_or_fatal();
                if (helper < 0)
                {
                    next_start = started + (int64) delay * 1000;
                    elog(LOG, "pg_connect retry in %u seconds", delay);
                    delay = Min(delay * 2, 30);
                }
            }
        }
        WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
                  200L, supervisor_wait_event);
    }
    proc_exit(0);
}
