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

-- Set up the tunnel from SQL (docs/research/sql-setup.md). The supervisor reads these
-- tables in the database that pg_connect.database names. Only the functions below
-- write them: they bypass row-level security, which has no policy so that no role
-- reads a row directly, and their writes are invisible to logical decoding.
CREATE SCHEMA pgconnect;
REVOKE ALL ON SCHEMA pgconnect FROM PUBLIC;
COMMENT ON SCHEMA pgconnect IS 'pg_connect setup; change it only with the pg_connect functions';

CREATE TABLE pgconnect.settings (
    authority text,
    vpc text,
    started boolean NOT NULL DEFAULT false,
    private_key text,
    public_key text,
    next_private_key text,
    next_public_key text,
    next_source bigint,         -- the next loopback address pg_connect_allow() may pick
    -- Where and in which server boot pg_connect_start() last ran, for pg_connect.autostart.
    started_timeline bigint,
    started_instance text,
    started_boot bigint,
    -- Refuse a peer whose session doesn't start with TLS.
    require_tls boolean NOT NULL DEFAULT true
);
CREATE TABLE pgconnect.peers (
    prefix cidr NOT NULL,
    source inet NOT NULL
);
ALTER TABLE pgconnect.settings ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY, REPLICA IDENTITY NOTHING;
ALTER TABLE pgconnect.peers ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY, REPLICA IDENTITY NOTHING;
-- pg_stats would show sampled key values to pg_read_all_stats.
ALTER TABLE pgconnect.settings ALTER private_key SET STATISTICS 0, ALTER next_private_key SET STATISTICS 0,
    ALTER public_key SET STATISTICS 0, ALTER next_public_key SET STATISTICS 0;
REVOKE ALL ON pgconnect.settings, pgconnect.peers FROM PUBLIC;

CREATE FUNCTION pg_connect_public_key() RETURNS text
AS 'MODULE_PATHNAME', 'pg_connect_public_key'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_public_key() IS
  'Public key of this server''s device key, as hex; creates the key on first use. Register it with Datum Connect';

CREATE FUNCTION pg_connect_configure(authority text DEFAULT NULL, vpc text DEFAULT NULL,
                                     require_tls boolean DEFAULT NULL) RETURNS void
AS 'MODULE_PATHNAME', 'pg_connect_configure'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_configure(text, text, boolean) IS
  'Set the gateway authority (host[:port]) and the gVPC (namespace/name) that registration printed, and whether peers must use TLS; NULL keeps a value';

CREATE FUNCTION pg_connect_allow(prefix cidr, source inet DEFAULT NULL) RETURNS inet
AS 'MODULE_PATHNAME', 'pg_connect_allow'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_allow(cidr, inet) IS
  'Admit peers in an IPv6 prefix; returns the loopback address their connections come from, for pg_hba.conf';

CREATE FUNCTION pg_connect_deny(prefix cidr) RETURNS boolean
AS 'MODULE_PATHNAME', 'pg_connect_deny'
LANGUAGE C STRICT VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_deny(cidr) IS
  'Remove the rule for a prefix and close its open sessions; false if there was none';

CREATE FUNCTION pg_connect_peers(OUT prefix cidr, OUT source inet) RETURNS SETOF record
AS 'MODULE_PATHNAME', 'pg_connect_peers'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_peers() IS 'The admitted prefixes and their loopback addresses';

CREATE FUNCTION pg_connect_start() RETURNS void
AS 'MODULE_PATHNAME', 'pg_connect_start'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_start() IS
  'Start the tunnel on this server when the transaction commits; pg_connect.autostart decides where it starts by itself later';

CREATE FUNCTION pg_connect_stop() RETURNS void
AS 'MODULE_PATHNAME', 'pg_connect_stop'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_stop() IS 'Stop the tunnel when the transaction commits';

CREATE FUNCTION pg_connect_rotate_key(apply boolean DEFAULT false) RETURNS text
AS 'MODULE_PATHNAME', 'pg_connect_rotate_key'
LANGUAGE C VOLATILE PARALLEL UNSAFE;
COMMENT ON FUNCTION pg_connect_rotate_key(boolean) IS
  'Create a new device key and return its public key; with apply, switch the tunnel to it';

CREATE FUNCTION pg_connect_status(OUT mode text, OUT state text, OUT detail text) RETURNS record
AS 'MODULE_PATHNAME', 'pg_connect_status'
LANGUAGE C VOLATILE PARALLEL SAFE;
COMMENT ON FUNCTION pg_connect_status() IS
  'What the supervisor is doing: mode files or sql, state, and why';

REVOKE ALL ON FUNCTION pg_connect_public_key(), pg_connect_configure(text, text, boolean), pg_connect_allow(cidr, inet),
    pg_connect_deny(cidr), pg_connect_peers(), pg_connect_start(), pg_connect_stop(),
    pg_connect_rotate_key(boolean), pg_connect_status() FROM PUBLIC;
