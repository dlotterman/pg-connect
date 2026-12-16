/*
 * Shared by pg_connect (supervisor) and pg_connect_oauth (validator module):
 * the names of the settings and how the validator socket path is resolved.
 * Both sides must resolve it identically, so there is one definition.
 */
#ifndef PG_CONNECT_OAUTH_H
#define PG_CONNECT_OAUTH_H

#include "postgres.h"
#include "miscadmin.h"

/* sun_path is 108 bytes on Linux including the NUL. */
#define PGC_OAUTH_SOCKET_MAX 107
#define PGC_OAUTH_DEFAULT_SOCKET "pg_connect_oauth.sock"
#define PGC_OAUTH_TIMEOUT_MIN_MS 50
#define PGC_OAUTH_TIMEOUT_MAX_MS 60000
#define PGC_OAUTH_TIMEOUT_DEFAULT_MS 2000
/* A 16 KiB token plus 1 KiB of JSON envelope and role (contract, "OAuth verification"). */
#define PGC_OAUTH_MAX_REQUEST (16 * 1024 + 1024)

/*
 * The socket the validator connects to and the helper binds: the configured
 * pg_connect.oauth_socket, else $PGDATA/pg_connect_oauth.sock. Returns false
 * (with *problem set) when the result is not usable as a Unix socket path.
 */
static inline bool
pgc_oauth_resolve_socket(const char *configured, char *out, size_t outsize, const char **problem)
{
    int n;

    if (configured != NULL && configured[0] != '\0')
        n = snprintf(out, outsize, "%s", configured);
    else if (DataDir != NULL)
        n = snprintf(out, outsize, "%s/%s", DataDir, PGC_OAUTH_DEFAULT_SOCKET);
    else
    {
        *problem = "the data directory is unknown";
        return false;
    }
    if (n < 0 || n > PGC_OAUTH_SOCKET_MAX || (size_t) n >= outsize)
    {
        *problem = "the socket path is longer than 107 bytes (the Unix socket limit); set pg_connect.oauth_socket to a shorter absolute path";
        return false;
    }
    if (out[0] != '/')
    {
        *problem = "the socket path must be absolute";
        return false;
    }
    return true;
}

#endif
