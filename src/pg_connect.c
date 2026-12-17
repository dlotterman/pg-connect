/*
 * pg_connect: PostgreSQL supervisor for the pg-connect-helper data plane.
 *
 * Ported from pg-iroh's supervisor (public domain). The helper contract is
 * docs/helper-contract.md (launch name pgc-supervised-v2, configuration PGCC0001,
 * status PGCS0001).
 */
#include "postgres.h"
#include "fmgr.h"
#include "funcapi.h"
#include "access/htup_details.h"
#include "catalog/pg_type_d.h"
#include "lib/stringinfo.h"
#include "utils/array.h"
#include "utils/timestamp.h"
#include "utils/inet.h"
#include "libpq/pqsignal.h"
#include "miscadmin.h"
#include "postmaster/bgworker.h"
#include "storage/ipc.h"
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
#include <arpa/inet.h>
#include <time.h>
#include "parent_death.h"
#include "pg_connect_oauth.h"
#if defined(__linux__)
#include <sys/xattr.h>
#endif
#include <sys/wait.h>
#include <unistd.h>

#define LAUNCH_NAME "pgc-supervised-v2"
#define CONFIG_HEADER "PGCC0001"
#define PGCS_LENGTH 232
#define PGCS_WORDS 28
#define STALE_MS 3000
/* The package version; test/ci/check_versions.py keeps it equal to pg_connect.control. */
#define PG_CONNECT_VERSION "0.1.2"

PG_MODULE_MAGIC;
PGDLLEXPORT void _PG_init(void);
PGDLLEXPORT void pg_connect_main(Datum arg);

/* GUCs. Strings default to "" and are validated by validate_config(). */
static bool enabled = false;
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
    /* Columns follow sql/pg_connect--0.1.2.sql; word numbers are contract section 2. */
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
    return "Use a dotted-decimal IPv4 loopback address and port from 1 through 65535 (for example 127.0.0.1:5432).";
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
DEFINE_CHECK_HOOK(check_vpc, validate_vpc)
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

/* Cross-field checks; NULL when the configuration is usable. */
static const char *
validate_config(void)
{
    if (helper_path[0] != '/')
        return "pg_connect.helper_path must be an absolute path when pg_connect.enabled is on";
    if (authority[0] == '\0')
        return "pg_connect.authority must be set when pg_connect.enabled is on";
    if (vpc[0] == '\0')
        return "pg_connect.vpc must be set (namespace/name) when pg_connect.enabled is on";
    if (policy_file[0] != '/')
        return "pg_connect.policy_file must be an absolute path when pg_connect.enabled is on";
    if ((key_file[0] != '\0') == (grant_file[0] != '\0'))
        return "exactly one of pg_connect.key_file and pg_connect.grant_file must be set when pg_connect.enabled is on";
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
static bool helper_ready = false;
static int helper_status = -1;
static int64 generation = 0;

/* The helper gets its settings over fd 4, never on its command line. Each message
 * holds the complete configuration. The first config_fixed bytes of the last one
 * sent hold what a running helper can't change; if they differ, it is restarted. */
static int helper_config = -1;
static StringInfoData config_sent;
static int config_fixed = 0;
/*
 * The highest values sent to this helper. Lowering max_connections ends no session,
 * and the helper keeps its old settings if it can't load the policy that came with
 * new ones. It doesn't report that, so allow for the longest drain it may still use.
 */
static int drain_limit_ms = 0;
static int sessions_limit = 0;
static uint64 last_sequence, last_sample_ms;

/* A failed clock must not leave the supervisor waiting on a deadline forever. */
static int64
monotonic_ms_or_fatal(void)
{
    struct timespec now;
    if (clock_gettime(CLOCK_MONOTONIC, &now) != 0)
        ereport(FATAL, (errmsg("pg_connect monotonic clock failed: %m")));
    return (int64) now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

static void
clear_helper_status(void)
{
    if (helper_status >= 0)
        close(helper_status);
    helper_status = -1;
    helper_entered = helper_ready = false;
    publish_readiness(false);
    last_sequence = last_sample_ms = 0;
}

/*
 * PGCS0001: 8-byte header then 28 LE u64 words (contract section 2). Returns the
 * name of the violated rule, or NULL. Never casts the wire to a C struct.
 */
static const char *
decode_packet(const unsigned char *packet, ssize_t length, uint64 *fields, uint64 now)
{
    int i, j;
    if (length != PGCS_LENGTH)
        return "bad_length";
    if (memcmp(packet, "PGCS0001", 8) != 0)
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
    if (now - fields[1] > STALE_MS)
        return "time_too_old";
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
    if (fields[27] != 0)
        return "reserved_word_nonzero";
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
                continue;
        }
        elog(LOG, "pg_connect lifecycle event=status_unavailable generation=%lld pid=%d received_bytes=%zd reason=%s expected_status=S/R/PGCS0001; check installed supervisor/helper compatibility and preceding helper stderr",
             (long long) generation, (int) helper, n, reason);
        clear_helper_status();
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

/* TERM, wait drain_limit_ms + 2 s (contract section 3), then KILL; always reap. */
static void
stop_helper(int code, Datum arg)
{
    clear_helper_status();
    if (helper > 0)
    {
        int status = 0;
        pid_t result = 0;
        int64 deadline = monotonic_ms_or_fatal() + (int64) drain_limit_ms + 2000;
        elog(LOG, "pg_connect lifecycle event=helper_stopping generation=%lld pid=%d timeout_ms=%lld",
             (long long) generation, (int) helper, (long long) (drain_limit_ms + 2000));
        kill(helper, SIGTERM);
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
        return false;
    }
    return true;
}

static bool
check_helper_executable(void)
{
    struct stat st;
    if (helper_path[0] != '/' || stat(helper_path, &st) != 0 ||
        !S_ISREG(st.st_mode) || (st.st_mode & 0022) != 0 ||
        (st.st_uid != 0 && st.st_uid != geteuid()) || access(helper_path, X_OK) != 0)
    {
        elog(LOG, "pg_connect lifecycle event=start_refused generation=%lld reason=bad_helper; helper must be an absolute, administrator-owned executable without group/world write permission", (long long) generation);
        return false;
    }
    /* Credential-changing execs can clear the death signal on both OSes. */
    if ((st.st_mode & (S_ISUID | S_ISGID)) != 0)
    {
        elog(LOG, "pg_connect lifecycle event=start_refused generation=%lld reason=helper_setid; helper must not have set-ID bits", (long long) generation);
        return false;
    }
    /* Linux executable capabilities can also change credentials at exec. */
#if defined(__linux__)
    errno = 0;
    if (getxattr(helper_path, "security.capability", NULL, 0) >= 0 ||
        (errno != ENODATA && errno != ENOTSUP))
    {
        elog(LOG, "pg_connect lifecycle event=start_refused generation=%lld reason=helper_capabilities; helper must have no file capabilities and readable capability metadata", (long long) generation);
        return false;
    }
#endif
    return true;
}

/* Every file the current settings name, before a helper that needs them starts. */
static bool
check_data_files(const char *event)
{
    return check_data_file(event, "policy_file", policy_file, false) &&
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

    resetStringInfo(message);
    appendBinaryStringInfo(message, CONFIG_HEADER, strlen(CONFIG_HEADER));
    put_setting(message, "authority", authority);
    put_setting(message, "endpoint", endpoint);
    put_setting(message, "server-name", server_name);
    put_setting(message, "vpc", vpc);
    put_setting(message, "ca-file", ca_file);
    put_setting(message, "key-file", key_file);
    put_setting(message, "grant-file", grant_file);
    put_setting(message, "backend", backend_address);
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
    fixed = message->len;
    put_setting(message, "policy", policy_file);
    put_number(message, "max-connections", max_connections);
    put_number(message, "max-pending", max_pending);
    put_number(message, "max-connections-per-peer", max_connections_per_peer);
    put_number(message, "setup-timeout-ms", setup_timeout_ms);
    put_number(message, "drain-timeout-ms", drain_timeout_ms);
    put_number(message, "keepalive-ms", keepalive_ms);
    return fixed;
}

/* Never blocks. A message is queued whole or not at all. */
static bool
send_config(int fd)
{
    ssize_t n;

    do
        n = send(fd, config_sent.data, config_sent.len, MSG_DONTWAIT | MSG_NOSIGNAL);
    while (n < 0 && errno == EINTR);
    if (n != config_sent.len)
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

    if (problem != NULL)
    {
        elog(WARNING, "pg_connect lifecycle event=reload_refused generation=%lld reason=bad_config: %s; the helper keeps its settings",
             (long long) generation, problem);
        return;
    }
    initStringInfo(&next);
    fixed = build_config(&next);
    same = fixed == config_fixed && memcmp(next.data, config_sent.data, fixed) == 0;
    if (same)
    {
        resetStringInfo(&config_sent);
        appendBinaryStringInfo(&config_sent, next.data, next.len);
    }
    pfree(next.data);
    if (!same)
    {
        if (!check_data_files("reload_refused"))
            return;
        elog(LOG, "pg_connect lifecycle event=reload_restart generation=%lld pid=%d; the new settings need a new helper, all tunnels disconnected",
             (long long) generation, (int) helper);
        stop_helper(0, (Datum) 0);
    }
    else if (send_config(helper_config))
        elog(LOG, "pg_connect lifecycle event=reload_forwarded generation=%lld pid=%d", (long long) generation, (int) helper);
    else if (errno != EPIPE && errno != ECONNRESET && errno != ECONNREFUSED)
    {
        /* A full queue: the helper no longer reads its settings. */
        elog(WARNING, "pg_connect could not send settings to the helper, restarting it: %m");
        stop_helper(0, (Datum) 0);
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
    const char *const argv[] = {helper_path, LAUNCH_NAME, "--status-fd", "3", "--config-fd", "4", NULL};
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
    if (!send_config(config[0]))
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
        execv(helper_path, (char *const *) argv);
        _exit(127);
    }
    close(channel[1]);
    close(config[1]);
    helper_status = channel[0];
    helper_config = config[0];
    helper = child;
    elog(LOG, "pg_connect lifecycle event=child_forked generation=%lld pid=%d", (long long) generation, (int) helper);
    return;

fail:
    close(channel[0]);
    close(channel[1]);
    close(config[0]);
    close(config[1]);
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
    reject_invalid_setting("pg_connect.authority", SETTING_STRING, 0, 0, 0, NULL, validate_token);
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
    reject_invalid_setting("pg_connect.oauth_issuer", SETTING_STRING, 0, 0, 0, NULL, validate_issuer);
    reject_invalid_setting("pg_connect.oauth_audience", SETTING_STRING, 0, 0, 0, NULL, validate_audience);
    reject_invalid_setting("pg_connect.oauth_identity_claim", SETTING_STRING, 0, 0, 0, NULL, validate_claim);
    reject_invalid_setting("pg_connect.oauth_ca_file", SETTING_STRING, 0, 0, 0, NULL, validate_path);
    reject_invalid_setting("pg_connect.oauth_socket", SETTING_STRING, 0, 0, 0, NULL, validate_oauth_socket);
    reject_invalid_setting("pg_connect.oauth_timeout_ms", SETTING_INT, PGC_OAUTH_TIMEOUT_MIN_MS, PGC_OAUTH_TIMEOUT_MAX_MS, GUC_UNIT_MS, NULL, NULL);
    DefineCustomBoolVariable("pg_connect.enabled", "Run the pg-connect helper under a supervisor.",
                             NULL, &enabled, false, PGC_POSTMASTER, GUC_SUPERUSER_ONLY, NULL, NULL, NULL);
    DefineCustomStringVariable("pg_connect.helper_path", "Absolute administrator-installed pg-connect-helper executable.",
                               NULL, &helper_path, "", PGC_POSTMASTER, GUC_SUPERUSER_ONLY, check_path, NULL, NULL);
    DefineCustomStringVariable("pg_connect.authority", "Provider :authority (host[:port]) of the Datum Connect gateway.",
                               NULL, &authority, "", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_token, NULL, NULL);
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
    DefineCustomStringVariable("pg_connect.backend_address", "Local PostgreSQL TCP target (IPv4 loopback host:port).",
                               NULL, &backend_address, "127.0.0.1:5432", PGC_SIGHUP, GUC_SUPERUSER_ONLY, check_address, NULL, NULL);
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
    if (!enabled)
        return;
    /* A misconfiguration is refused at server start rather than retried forever. */
    if ((problem = validate_config()) != NULL)
        ereport(ERROR, (errcode(ERRCODE_INVALID_PARAMETER_VALUE), errmsg("%s", problem)));

    memset(&worker, 0, sizeof(worker));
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
    /* Register in the worker, after PostgreSQL shared-memory initialization.
     * PG15/16 have no public custom wait-event API. */
#if PG_VERSION_NUM >= 170000
    supervisor_wait_event = WaitEventExtensionNew("PgConnectSupervisorMain");
#endif
    MemoryContextSwitchTo(TopMemoryContext);
    initStringInfo(&config_sent);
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
    before_shmem_exit(stop_helper, (Datum) 0);
    BackgroundWorkerUnblockSignals();
    elog(LOG, "pg_connect started pid=%d", MyProcPid);
    while (!stopping)
    {
        int status;
        ResetLatch(MyLatch);
        if (reload_requested)
        {
            reload_requested = false;
            ProcessConfigFile(PGC_SIGHUP);
            if (helper > 0)
                reconfigure_helper();
            if (helper < 0)
            {
                /* Parked, waiting to retry, or just stopped: start with the new settings now. */
                if (parked)
                    elog(LOG, "pg_connect lifecycle event=unparked cause=reload");
                parked = false;
                next_start = 0;
                delay = 1;
            }
        }
        if (restart_requested)
        {
            restart_requested = false;
            elog(LOG, "pg_connect administrator requested helper restart; all tunnels disconnected");
            stop_helper(0, (Datum) 0);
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
                    elog(LOG, "pg_connect lifecycle event=helper_startup_unconfirmed generation=%lld pid=%d expected_launch=" LAUNCH_NAME " expected_status=S/R/PGCS0001; check installed supervisor/helper compatibility and preceding helper stderr", (long long) generation, (int) helper);
                clear_helper_status();
                close_helper_config();
                log_helper_exit(status);
                helper = -1;
                if (WIFEXITED(status) && WEXITSTATUS(status) == 4)
                {
                    parked = true;
                    ereport(WARNING,
                            (errmsg("pg_connect lifecycle event=parked reason=session_replaced generation=%lld", (long long) generation),
                             errdetail("Another client connected with the same credential and took over the session."),
                             errhint("Stop the other client, then run pg_reload_conf() or restart the server to resume.")));
                    continue;
                }
                if (monotonic_ms_or_fatal() - started >= 60000)
                    delay = 1;
                next_start = monotonic_ms_or_fatal() + (int64) delay * 1000;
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
        if (!stopping && !parked && helper < 0 && monotonic_ms_or_fatal() >= next_start)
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
        WaitLatch(MyLatch, WL_LATCH_SET | WL_TIMEOUT | WL_EXIT_ON_PM_DEATH,
                  200L, supervisor_wait_event);
    }
    proc_exit(0);
}
