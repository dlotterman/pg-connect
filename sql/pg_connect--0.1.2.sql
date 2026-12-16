\echo Use "CREATE EXTENSION pg_connect" to load this file. \quit

CREATE FUNCTION pg_connect_version() RETURNS text
AS 'MODULE_PATHNAME', 'pg_connect_version'
LANGUAGE C IMMUTABLE STRICT PARALLEL SAFE;
COMMENT ON FUNCTION pg_connect_version() IS
  'Version of the loaded pg_connect module (equal to the extension and helper versions)';

CREATE FUNCTION pg_connect_ready() RETURNS boolean
AS 'MODULE_PATHNAME', 'pg_connect_ready'
LANGUAGE C VOLATILE PARALLEL SAFE;
REVOKE ALL ON FUNCTION pg_connect_ready() FROM PUBLIC;
COMMENT ON FUNCTION pg_connect_ready() IS
  'Current helper startup readiness (listener bound) as observed by the supervisor; not continued tunnel health';

CREATE FUNCTION pg_connect_stats(
    OUT generation bigint,
    OUT observed_at timestamptz,
    OUT stale boolean,
    OUT sequence numeric,
    OUT state text,
    OUT transport text,
    OUT reconnects numeric,
    OUT tunnel_packets_in numeric,
    OUT tunnel_packets_out numeric,
    OUT tunnel_bytes_in numeric,
    OUT tunnel_bytes_out numeric,
    OUT tunnel_packets_dropped numeric,
    OUT listener_bound boolean,
    OUT address inet,
    OUT sessions_open bigint,
    OUT sessions_accepted numeric,
    OUT refused_no_policy numeric,
    OUT refused_global_limit numeric,
    OUT refused_peer_limit numeric,
    OUT refused_pending_limit numeric,
    OUT backend_dial_failures numeric,
    OUT bytes_peer_to_backend numeric,
    OUT bytes_backend_to_peer numeric,
    OUT sessions_closed_policy_reload numeric,
    OUT sessions_closed_address_change numeric,
    OUT policy_generation numeric,
    OUT policy_rules numeric,
    OUT setup_latency_ms numeric
) RETURNS record
AS 'MODULE_PATHNAME', 'pg_connect_stats'
LANGUAGE C VOLATILE PARALLEL SAFE;
REVOKE ALL ON FUNCTION pg_connect_stats() FROM PUBLIC;
COMMENT ON FUNCTION pg_connect_stats() IS
  'Latest validated helper statistics, one row; all columns but stale are NULL without a current-generation sample; stale after 3 seconds; counters reset per generation';
