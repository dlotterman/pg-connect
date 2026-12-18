/*
 * pg_connect_oauth: PostgreSQL 18+ OAuth validator module for pg_connect.
 *
 * The module holds no crypto and does no HTTP. It hands the bearer token to the
 * pg-connect-helper over a Unix socket and trusts only the helper's verdict
 * (docs/helper-contract.md, "OAuth verification"). It fails closed, and it never
 * waits longer than pg_connect.oauth_timeout_ms for the helper.
 *
 *   oauth_validator_libraries = 'pg_connect_oauth'
 *   pg_hba.conf: hostssl ... oauth issuer="https://auth.datum.net" scope="openid email"
 *                validator=pg_connect_oauth map=datum
 *
 * The settings pg_connect.oauth_socket and pg_connect.oauth_timeout_ms are
 * defined by the pg_connect library when it is preloaded; they are read here
 * with GetConfigOption(), so they also work as plain placeholders when it is not.
 */
#include "postgres.h"
#include "fmgr.h"
#include "libpq/oauth.h"
#include "lib/stringinfo.h"
#include "mb/pg_wchar.h"
#include "utils/guc.h"
#include "pg_connect_oauth.h"

#include <errno.h>
#include <poll.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

PG_MODULE_MAGIC;

#define RESPONSE_MAX 4096
#define IDENTITY_MAX 512

typedef struct ValidatorConfig
{
    char socket[PGC_OAUTH_SOCKET_MAX + 1];
    int timeout_ms;
    const char *problem;        /* non-NULL: refuse every token */
} ValidatorConfig;

static void validator_startup(ValidatorModuleState *state);
static bool validator_validate(const ValidatorModuleState *state, const char *token,
                               const char *role, ValidatorModuleResult *result);

static const OAuthValidatorCallbacks callbacks = {
    PG_OAUTH_VALIDATOR_MAGIC,
    validator_startup,
    NULL,
    validator_validate
};

const OAuthValidatorCallbacks *
_PG_oauth_validator_module_init(void)
{
    return &callbacks;
}

static void
validator_startup(ValidatorModuleState *state)
{
    ValidatorConfig *cfg = palloc0(sizeof(ValidatorConfig));
    const char *raw_socket = GetConfigOption("pg_connect.oauth_socket", true, false);
    const char *raw_timeout = GetConfigOption("pg_connect.oauth_timeout_ms", true, false);
    const char *problem = NULL;

    cfg->timeout_ms = PGC_OAUTH_TIMEOUT_DEFAULT_MS;
    if (raw_timeout != NULL && raw_timeout[0] != '\0')
    {
        int v;
        if (!parse_int(raw_timeout, &v, GUC_UNIT_MS, NULL) ||
            v < PGC_OAUTH_TIMEOUT_MIN_MS || v > PGC_OAUTH_TIMEOUT_MAX_MS)
            cfg->problem = "pg_connect.oauth_timeout_ms is invalid (50 to 60000 ms)";
        else
            cfg->timeout_ms = v;
    }
    if (!pgc_oauth_resolve_socket(raw_socket, cfg->socket, sizeof(cfg->socket), &problem))
        cfg->problem = problem;
    state->private_data = cfg;
}

static int64
now_ms(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (int64) t.tv_sec * 1000 + t.tv_nsec / 1000000;
}

/* Wait for fd to become ready; false on timeout or error. EINTR retries against the deadline. */
static bool
wait_fd(int fd, short events, int64 deadline)
{
    for (;;)
    {
        int64 left = deadline - now_ms();
        struct pollfd p;
        int rc;

        if (left <= 0)
            return false;
        p.fd = fd;
        p.events = events;
        p.revents = 0;
        rc = poll(&p, 1, (int) Min(left, 60000));
        if (rc > 0)
            return true;
        if (rc < 0 && errno != EINTR)
            return false;
    }
}

/* JSON string body (no quotes). Bytes >= 0x80 pass through: the caller's strings are in the server encoding. */
static void
append_json_string(StringInfo buf, const char *s)
{
    const unsigned char *p;
    for (p = (const unsigned char *) s; *p; p++)
    {
        switch (*p)
        {
            case '"': appendStringInfoString(buf, "\\\""); break;
            case '\\': appendStringInfoString(buf, "\\\\"); break;
            case '\n': appendStringInfoString(buf, "\\n"); break;
            case '\r': appendStringInfoString(buf, "\\r"); break;
            case '\t': appendStringInfoString(buf, "\\t"); break;
            default:
                if (*p < 0x20 || *p == 0x7f)
                    appendStringInfo(buf, "\\u%04x", *p);
                else
                    appendStringInfoChar(buf, (char) *p);
        }
    }
}

/* ---- Strict parser for the helper's one-line reply ------------------------ */

typedef struct Reply
{
    bool have_v, have_ok, have_authn, have_reason;
    long v;
    bool ok;
    char *authn_id;
    char *reason;
} Reply;

static const char *
skip_ws(const char *p, const char *end)
{
    while (p < end && (*p == ' ' || *p == '\t'))
        p++;
    return p;
}

static int
hex4(const char *p, const char *end, unsigned int *out)
{
    unsigned int v = 0;
    int i;
    if (end - p < 4)
        return 0;
    for (i = 0; i < 4; i++)
    {
        char c = p[i];
        v <<= 4;
        if (c >= '0' && c <= '9') v |= c - '0';
        else if (c >= 'a' && c <= 'f') v |= c - 'a' + 10;
        else if (c >= 'A' && c <= 'F') v |= c - 'A' + 10;
        else return 0;
    }
    *out = v;
    return 1;
}

static int
put_utf8(char *o, unsigned int cp)
{
    if (cp < 0x80) { o[0] = (char) cp; return 1; }
    if (cp < 0x800) { o[0] = (char) (0xC0 | (cp >> 6)); o[1] = (char) (0x80 | (cp & 0x3F)); return 2; }
    if (cp < 0x10000)
    {
        o[0] = (char) (0xE0 | (cp >> 12)); o[1] = (char) (0x80 | ((cp >> 6) & 0x3F)); o[2] = (char) (0x80 | (cp & 0x3F));
        return 3;
    }
    o[0] = (char) (0xF0 | (cp >> 18)); o[1] = (char) (0x80 | ((cp >> 12) & 0x3F));
    o[2] = (char) (0x80 | ((cp >> 6) & 0x3F)); o[3] = (char) (0x80 | (cp & 0x3F));
    return 4;
}

/* Parse a JSON string at *pp (which points at the opening quote). Returns a palloc'd, NUL-free, UTF-8 string or NULL. */
static char *
parse_string(const char **pp, const char *end)
{
    const char *p = *pp;
    char *out, *o;

    if (p >= end || *p != '"')
        return NULL;
    p++;
    o = out = palloc((end - p) + 1);
    while (p < end && *p != '"')
    {
        unsigned char c = (unsigned char) *p;
        if (c < 0x20)
            return NULL;        /* raw control characters are not valid JSON */
        if (c != '\\')
        {
            *o++ = *p++;
            continue;
        }
        p++;
        if (p >= end)
            return NULL;
        switch (*p++)
        {
            case '"': *o++ = '"'; break;
            case '\\': *o++ = '\\'; break;
            case '/': *o++ = '/'; break;
            case 'b': *o++ = '\b'; break;
            case 'f': *o++ = '\f'; break;
            case 'n': *o++ = '\n'; break;
            case 'r': *o++ = '\r'; break;
            case 't': *o++ = '\t'; break;
            case 'u':
            {
                unsigned int cp, lo;
                if (!hex4(p, end, &cp))
                    return NULL;
                p += 4;
                if (cp >= 0xD800 && cp <= 0xDBFF)
                {
                    /* a high surrogate needs its low half */
                    if (end - p < 6 || p[0] != '\\' || p[1] != 'u' || !hex4(p + 2, end, &lo) || lo < 0xDC00 || lo > 0xDFFF)
                        return NULL;
                    p += 6;
                    cp = 0x10000 + ((cp - 0xD800) << 10) + (lo - 0xDC00);
                }
                else if (cp >= 0xDC00 && cp <= 0xDFFF)
                    return NULL;
                if (cp == 0)
                    return NULL;    /* no NUL in a C string */
                o += put_utf8(o, cp);
                break;
            }
            default:
                return NULL;
        }
    }
    if (p >= end)
        return NULL;            /* unterminated */
    *o = '\0';
    *pp = p + 1;
    return out;
}

/* The only shape accepted: {"v":1,"ok":true|false[,"authn_id":"..."][,"reason":"..."]} in any key order, no unknown keys, no duplicates. */
static bool
parse_reply(const char *s, size_t len, Reply *r)
{
    const char *p = s, *end = s + len;

    memset(r, 0, sizeof(*r));
    p = skip_ws(p, end);
    if (p >= end || *p++ != '{')
        return false;
    p = skip_ws(p, end);
    if (p < end && *p == '}')
        return false;
    for (;;)
    {
        char *key;
        p = skip_ws(p, end);
        if ((key = parse_string(&p, end)) == NULL)
            return false;
        p = skip_ws(p, end);
        if (p >= end || *p++ != ':')
            return false;
        p = skip_ws(p, end);
        if (strcmp(key, "v") == 0 && !r->have_v)
        {
            long n = 0;
            const char *d = p;
            while (p < end && *p >= '0' && *p <= '9' && p - d < 6)
                n = n * 10 + (*p++ - '0');
            if (p == d)
                return false;
            r->v = n;
            r->have_v = true;
        }
        else if (strcmp(key, "ok") == 0 && !r->have_ok)
        {
            if (end - p >= 4 && strncmp(p, "true", 4) == 0) { r->ok = true; p += 4; }
            else if (end - p >= 5 && strncmp(p, "false", 5) == 0) { r->ok = false; p += 5; }
            else return false;
            r->have_ok = true;
        }
        else if (strcmp(key, "authn_id") == 0 && !r->have_authn)
        {
            if ((r->authn_id = parse_string(&p, end)) == NULL)
                return false;
            r->have_authn = true;
        }
        else if (strcmp(key, "reason") == 0 && !r->have_reason)
        {
            if ((r->reason = parse_string(&p, end)) == NULL)
                return false;
            r->have_reason = true;
        }
        else
            return false;       /* unknown or duplicate key */
        p = skip_ws(p, end);
        if (p >= end)
            return false;
        if (*p == ',')
        {
            p++;
            continue;
        }
        if (*p == '}')
        {
            p++;
            break;
        }
        return false;
    }
    return skip_ws(p, end) == end;
}

/* Log-safe copy of a reason: a-z 0-9 _ - only, at most 48 bytes. */
static const char *
safe_reason(const char *reason)
{
    char *out = palloc(49);
    int i = 0;
    for (; reason != NULL && reason[i] != '\0' && i < 48; i++)
    {
        char c = reason[i];
        out[i] = ((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') ? c : '?';
    }
    out[i] = '\0';
    return out;
}

/* ---- The exchange ---------------------------------------------------------- */

/* The user of the process at the other end of a connected Unix socket. */
static bool
peer_uid(int fd, uid_t *uid)
{
#if defined(SO_PEERCRED)
    struct ucred cred;
    socklen_t len = sizeof(cred);

    if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &cred, &len) != 0)
        return false;
    *uid = cred.uid;
    return true;
#else
    gid_t gid;

    return getpeereid(fd, uid, &gid) == 0;
#endif
}

/*
 * One request/reply. Returns 1 when the helper answered (reply in *r), 0 when the
 * exchange failed (a LOG line says why). Never blocks past the deadline.
 */
static int
exchange(const ValidatorConfig *cfg, const char *request, size_t reqlen, char *reply, size_t replysize,
         size_t *replylen)
{
    struct sockaddr_un addr;
    int64 deadline = now_ms() + cfg->timeout_ms;
    int fd, rc;
    size_t sent = 0, got = 0;
    uid_t peer;

    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    memcpy(addr.sun_path, cfg->socket, strlen(cfg->socket) + 1);
    fd = socket(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    if (fd < 0)
    {
        elog(LOG, "pg_connect_oauth: could not create a socket: %m (failing closed)");
        return 0;
    }
    for (;;)
    {
        rc = connect(fd, (struct sockaddr *) &addr, sizeof(addr));
        if (rc == 0)
            break;
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN)    /* the helper's accept queue is full: retry until the deadline */
        {
            if (now_ms() >= deadline)
            {
                elog(LOG, "pg_connect_oauth: the helper at %s did not accept within %d ms (failing closed)", cfg->socket, cfg->timeout_ms);
                close(fd);
                return 0;
            }
            pg_usleep(5000);
            continue;
        }
        elog(LOG, "pg_connect_oauth: the helper is unreachable at %s: %m (failing closed)", cfg->socket);
        close(fd);
        return 0;
    }
    /* Only talk to a helper running as the server's own user. */
    if (!peer_uid(fd, &peer) || peer != geteuid())
    {
        elog(LOG, "pg_connect_oauth: the socket %s is not owned by the server's user; refusing to send a token (failing closed)", cfg->socket);
        close(fd);
        return 0;
    }
    while (sent < reqlen)
    {
        ssize_t n = send(fd, request + sent, reqlen - sent, MSG_NOSIGNAL);
        if (n > 0)
        {
            sent += (size_t) n;
            continue;
        }
        if (n < 0 && errno == EINTR)
            continue;
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK))
        {
            if (wait_fd(fd, POLLOUT, deadline))
                continue;
            elog(LOG, "pg_connect_oauth: timed out after %d ms sending to the helper (failing closed)", cfg->timeout_ms);
            close(fd);
            return 0;
        }
        elog(LOG, "pg_connect_oauth: could not send to the helper: %m (failing closed)");
        close(fd);
        return 0;
    }
    for (;;)
    {
        ssize_t n;
        if (got >= replysize)
        {
            elog(LOG, "pg_connect_oauth: the helper's reply is longer than %d bytes (failing closed)", (int) replysize);
            close(fd);
            return 0;
        }
        n = recv(fd, reply + got, replysize - got, 0);
        if (n > 0)
        {
            got += (size_t) n;
            if (memchr(reply, '\n', got) != NULL)
                break;
            continue;
        }
        if (n == 0)
        {
            elog(LOG, "pg_connect_oauth: the helper closed the connection without a complete reply (failing closed)");
            close(fd);
            return 0;
        }
        if (errno == EINTR)
            continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK)
        {
            if (wait_fd(fd, POLLIN, deadline))
                continue;
            elog(LOG, "pg_connect_oauth: the helper did not answer within %d ms (failing closed)", cfg->timeout_ms);
            close(fd);
            return 0;
        }
        elog(LOG, "pg_connect_oauth: could not read the helper's reply: %m (failing closed)");
        close(fd);
        return 0;
    }
    close(fd);
    *replylen = (size_t) ((char *) memchr(reply, '\n', got) - reply);
    return 1;
}

static void
deny(ValidatorModuleResult *result, const char *detail)
{
    result->authorized = false;
    result->authn_id = NULL;
#if PG_VERSION_NUM >= 190000
    result->error_detail = pstrdup(detail);
#else
    (void) detail;
#endif
}

static bool
validator_validate(const ValidatorModuleState *state, const char *token, const char *role,
                   ValidatorModuleResult *result)
{
    const ValidatorConfig *cfg = (const ValidatorConfig *) state->private_data;
    StringInfoData req;
    char reply[RESPONSE_MAX];
    size_t replylen = 0;
    Reply r;
    int ok;

    result->authorized = false;
    result->authn_id = NULL;
    if (cfg == NULL || cfg->problem != NULL)
    {
        elog(LOG, "pg_connect_oauth: not configured: %s (failing closed)", cfg ? cfg->problem : "no state");
        return false;
    }
    if (token == NULL || token[0] == '\0' || role == NULL)
        return false;
    initStringInfo(&req);
    appendStringInfoString(&req, "{\"v\":1,\"token\":\"");
    append_json_string(&req, token);
    appendStringInfoString(&req, "\",\"role\":\"");
    append_json_string(&req, role);
    appendStringInfoString(&req, "\"}\n");
    if (req.len > PGC_OAUTH_MAX_REQUEST)
    {
        elog(LOG, "pg_connect_oauth: the token is too large for the helper protocol (failing closed)");
        pfree(req.data);
        return false;
    }
    ok = exchange(cfg, req.data, (size_t) req.len, reply, sizeof(reply), &replylen);
    /* Do not leave the token in freed memory longer than needed. */
    explicit_bzero(req.data, req.len);
    pfree(req.data);
    if (!ok)
        return false;
    if (!parse_reply(reply, replylen, &r) || !r.have_v || r.v != 1 || !r.have_ok ||
        (r.ok && (!r.have_authn || r.have_reason)) || (!r.ok && (!r.have_reason || r.have_authn)))
    {
        elog(LOG, "pg_connect_oauth: the helper's reply is malformed (failing closed)");
        return false;
    }
    if (!r.ok)
    {
        const char *why = safe_reason(r.reason);
        elog(LOG, "pg_connect_oauth: token rejected by the helper for role \"%s\": reason=%s", role, why);
        deny(result, why);
        return true;            /* validation ran; the bearer is not authorized */
    }
    if (r.authn_id[0] == '\0' || strlen(r.authn_id) > IDENTITY_MAX ||
        pg_verify_mbstr(PG_UTF8, r.authn_id, (int) strlen(r.authn_id), true) == false)
    {
        elog(LOG, "pg_connect_oauth: the helper returned an unusable identity (failing closed)");
        return false;
    }
    result->authn_id = pstrdup(r.authn_id);
    result->authorized = true;
    return true;
}
