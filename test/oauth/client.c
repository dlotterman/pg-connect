/*
 * Test libpq client that supplies a bearer token through the
 * PQAUTHDATA_OAUTH_BEARER_TOKEN hook (adapted from the first OAuth lab client).
 *
 *   oauth-client CONNINFO TOKENFILE [QUERY]
 *
 * Prints "CONNECTED role=<current_user> system_user=<system_user> tls=<version>" or
 * "CONNECT FAILED: <libpq message>". The token is read from a file and never printed.
 * Needs libpq >= 18 headers (PQAUTHDATA_OAUTH_BEARER_TOKEN).
 */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <libpq-fe.h>

static char tok[65536];

static int
hook(PGauthData type, PGconn *conn, void *data)
{
    PGoauthBearerRequest *r;

    if (type != PQAUTHDATA_OAUTH_BEARER_TOKEN)
        return PQdefaultAuthDataHook(type, conn, data);
    r = data;
    fprintf(stderr, "hook: server asked for a token (discovery=%s scope=%s)\n",
            r->openid_configuration, r->scope ? r->scope : "(none)");
    r->token = tok;
    return 1;
}

int
main(int argc, char **argv)
{
    FILE *f;
    PGconn *c;
    PGresult *r;
    const char *query = "select current_user, coalesce(system_user::text, ''), "
                        "(select version from pg_stat_ssl where pid = pg_backend_pid())";

    if (argc < 3)
        return 2;
    f = fopen(argv[2], "r");
    if (!f || !fgets(tok, sizeof tok, f))
        return 2;
    fclose(f);
    tok[strcspn(tok, "\r\n")] = 0;
    if (argc > 3)
        query = argv[3];
    PQsetAuthDataHook(hook);
    c = PQconnectdb(argv[1]);
    if (PQstatus(c) != CONNECTION_OK)
    {
        printf("CONNECT FAILED: %s", PQerrorMessage(c));
        return 1;
    }
    r = PQexec(c, query);
    if (PQresultStatus(r) != PGRES_TUPLES_OK)
    {
        printf("QUERY FAILED: %s", PQerrorMessage(c));
        return 1;
    }
    if (PQnfields(r) == 3)
        printf("CONNECTED role=%s system_user=%s tls=%s\n", PQgetvalue(r, 0, 0), PQgetvalue(r, 0, 1), PQgetvalue(r, 0, 2));
    else
        printf("CONNECTED result=%s\n", PQgetvalue(r, 0, 0));
    PQclear(r);
    PQfinish(c);
    return 0;
}
