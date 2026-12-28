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
    char *started_instance;     /* pg_connect.instance where pg_connect_start() last ran */
    uint32 started_timeline;    /* the timeline it ran on; 0 if unknown */
    uint64 started_boot;        /* pgc_boot() where it ran; 0 if unknown */
    uint32 timeline;            /* this server's timeline */
    bool require_tls;           /* refuse a peer whose session doesn't start with TLS */
    bool key_pending;           /* pg_connect_rotate_key() made a key that isn't applied yet */
} PgcSqlConfig;

/*
 * The head of the reader worker's shared memory; the result queue follows it. The
 * reader writes the first error it reports here, so that a reader that can't connect
 * still tells the supervisor why.
 */
typedef struct PgcReaderShared
{
    int sqlerrcode;
    char message[256];
} PgcReaderShared;

#define PGC_READER_QUEUE (128 * 1024)

/* pg_connect_sql.c */
extern void pgc_sql_init(void);
extern bool pgc_sql_read(PgcSqlConfig *config);
extern int pgc_sql_parse(const char *data, Size length, PgcSqlConfig *config);
extern PGDLLEXPORT void pg_connect_reader_main(Datum arg);

/* pg_connect.c */
extern char *pgc_database;
extern char *pgc_instance;
extern bool pgc_preloaded(void);
extern uint64 pgc_boot(void);
extern void pgc_wake_supervisor(bool start);
extern const char *pgc_helper_path(void);
extern const char *pgc_helper_problem(void);
extern const char *pgc_validate_authority(const char *value);
extern const char *pgc_validate_vpc(const char *value);

/*
 * Release modules are built on a current Debian and must still load where glibc
 * is older. glibc 2.38 added strlcpy and renamed strtoul to __isoc23_strtoul, so
 * copy with PostgreSQL's own snprintf and parse decimal numbers here instead.
 */
static inline void
pgc_strlcpy(char *dst, const char *src, size_t size)
{
    snprintf(dst, size, "%s", src);
}

static inline uint64
pgc_parse_u64(const char *s)
{
    uint64 value = 0;

    while (*s >= '0' && *s <= '9')
        value = value * 10 + (uint64) (*s++ - '0');
    return value;
}

#endif
