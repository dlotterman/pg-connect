/* Shared by the supervisor (pg_connect.c) and the SQL setup functions (pg_connect_sql.c). */
#ifndef PG_CONNECT_H
#define PG_CONNECT_H

#include "postgres.h"

/* What the SQL functions stored, as the supervisor needs it. Strings are never NULL. */
typedef struct PgcSqlConfig
{
    bool installed;             /* the extension exists in pg_connect.database */
    bool started;
    char *authority;
    char *vpc;
    char *private_key;          /* 64 hex characters; never log it */
    char *policy;
} PgcSqlConfig;

/* pg_connect_sql.c */
extern void pgc_sql_init(void);
extern bool pgc_sql_read(PgcSqlConfig *config);

/* pg_connect.c */
extern char *pgc_database;
extern bool pgc_preloaded(void);
extern void pgc_wake_supervisor(bool start);
extern const char *pgc_helper_path(void);
extern const char *pgc_helper_problem(void);
extern const char *pgc_validate_authority(const char *value);
extern const char *pgc_validate_vpc(const char *value);

#endif
