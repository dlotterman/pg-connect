-- Extension installs, reports its version and is inert unless the supervisor runs.
CREATE EXTENSION pg_connect;
SELECT extversion FROM pg_extension WHERE extname = 'pg_connect';
SELECT pg_connect_version() = extversion AS module_matches FROM pg_extension WHERE extname = 'pg_connect';
SELECT pg_connect_ready();
-- Stats shape: one row, fixed columns and types.
SELECT count(*) FROM pg_connect_stats();
SELECT n, a AS column_and_type
  FROM unnest(string_to_array(pg_get_function_arguments('pg_connect_stats'::regproc), ', ')) WITH ORDINALITY t(a, n)
  ORDER BY n;
-- Without a current-generation sample everything but "stale" is NULL.
SELECT stale, generation IS NULL AS generation_null, observed_at IS NULL AS observed_null, state IS NULL AS state_null,
       transport IS NULL AS transport_null, address IS NULL AS address_null, sessions_open IS NULL AS open_null,
       setup_latency_ms IS NULL AS latency_null
  FROM pg_connect_stats();
-- Resources shape, and the same NULLs.
SELECT n, a AS column_and_type
  FROM unnest(string_to_array(pg_get_function_arguments('pg_connect_resources'::regproc), ', ')) WITH ORDINALITY t(a, n)
  ORDER BY n;
SELECT stale, generation IS NULL AS generation_null, memory_bytes IS NULL AS memory_null,
       sandbox IS NULL AS sandbox_null, landlock_abi IS NULL AS abi_null
  FROM pg_connect_resources();
-- Every function but pg_connect_version() is revoked from PUBLIC.
SELECT proname, EXISTS (SELECT 1 FROM aclexplode(proacl) a WHERE a.grantee = 0) AS public_grant
  FROM pg_proc WHERE proname LIKE 'pg\_connect\_%' AND proname <> 'pg_connect_version' ORDER BY 1;
CREATE ROLE pgc_regress_nobody;
SET ROLE pgc_regress_nobody;
SELECT pg_connect_ready();
SELECT * FROM pg_connect_stats();
RESET ROLE;
SELECT has_function_privilege('pgc_regress_nobody', 'pg_connect_ready()', 'EXECUTE') AS nobody_ready,
       has_function_privilege('pgc_regress_nobody', 'pg_connect_stats()', 'EXECUTE') AS nobody_stats;
DROP ROLE pgc_regress_nobody;
DROP EXTENSION pg_connect;
SELECT count(*) FROM pg_proc WHERE proname IN ('pg_connect_ready', 'pg_connect_stats');

-- An existing installation can update without recreating the functions.
CREATE EXTENSION pg_connect VERSION '0.1.0';
ALTER EXTENSION pg_connect UPDATE;
DO $$
BEGIN
    IF (SELECT extversion FROM pg_extension WHERE extname = 'pg_connect') <> pg_connect_version() THEN
        RAISE EXCEPTION 'extension and module versions differ after update';
    END IF;
END
$$;
DROP EXTENSION pg_connect;

-- The upgrade from the last release, as docs/install.md gives it, adds the new functions
-- and leaves them revoked from PUBLIC.
CREATE EXTENSION pg_connect VERSION '0.2.0';
ALTER EXTENSION pg_connect UPDATE;
SELECT p::regprocedure AS function, has_function_privilege('public', p, 'EXECUTE') AS public_grant
  FROM unnest(ARRAY['pg_connect_registration(text, text, text, text, text)', 'pg_connect_configure_from(jsonb)',
                     'pg_connect_resources()']) AS p
  ORDER BY p;
DROP EXTENSION pg_connect;
