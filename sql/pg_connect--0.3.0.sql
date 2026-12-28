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

CREATE FUNCTION pg_connect_resources(
    OUT generation bigint,
    OUT observed_at timestamptz,
    OUT stale boolean,
    OUT memory_bytes bigint,
    OUT memory_limit_bytes bigint,
    OUT open_files bigint,
    OUT open_files_limit bigint,
    OUT goroutines bigint,
    OUT threads bigint,
    OUT sandbox text[],
    OUT landlock_abi integer
) RETURNS record
AS 'MODULE_PATHNAME', 'pg_connect_resources'
LANGUAGE C VOLATILE PARALLEL SAFE;
REVOKE ALL ON FUNCTION pg_connect_resources() FROM PUBLIC;
COMMENT ON FUNCTION pg_connect_resources() IS
  'The helper''s memory, files, goroutines, threads and confinement from its latest validated sample, one row; NULLs and stale as in pg_connect_stats()';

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

-- Register without leaving SQL (docs/research/sql-admin.md). Neither function talks to
-- Datum: apply the objects with datumctl or the portal, then pass back the binding.
CREATE FUNCTION pg_connect_registration(name text, gateway text, network text DEFAULT 'default',
                                        namespace text DEFAULT 'default', public_key text DEFAULT NULL)
RETURNS text
LANGUAGE plpgsql VOLATILE PARALLEL UNSAFE
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    labels constant jsonb := '{"app.kubernetes.io/managed-by": "pg-connect"}';
    arg text;
    connector jsonb;
    binding jsonb;
BEGIN
    FOREACH arg IN ARRAY ARRAY['name', 'gateway', 'network', 'namespace'] LOOP
        IF NOT coalesce(CASE arg WHEN 'name' THEN name WHEN 'gateway' THEN gateway
                                 WHEN 'network' THEN network ELSE namespace END
                        ~ '^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$', false) THEN
            RAISE EXCEPTION 'invalid %', arg
                USING ERRCODE = 'invalid_parameter_value',
                      DETAIL = 'Use lowercase letters, digits, "-" and ".", starting and ending with a letter or digit.';
        END IF;
    END LOOP;
    public_key := coalesce(public_key, @extschema@.pg_connect_public_key());
    IF public_key !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'invalid public_key'
            USING ERRCODE = 'invalid_parameter_value', DETAIL = 'Want an Ed25519 public key as 64 lowercase hex characters.';
    END IF;
    connector := jsonb_build_object(
        'apiVersion', 'connect.datumapis.com/v1alpha1', 'kind', 'Connector',
        'metadata', jsonb_build_object('name', name, 'namespace', namespace, 'labels', labels),
        'spec', jsonb_build_object('publicKey', public_key, 'classRef', 'connect-masque-v1'));
    binding := jsonb_build_object(
        'apiVersion', 'connect.datumapis.com/v1alpha1', 'kind', 'ConnectNetworkBinding',
        'metadata', jsonb_build_object('name', name, 'namespace', namespace, 'labels', labels),
        'spec', jsonb_build_object('connectorRef', name, 'gatewayRef', gateway, 'networkRef', network));
    RETURN connector::text || E'\n---\n' || binding::text || E'\n';
END
$$;
COMMENT ON FUNCTION pg_connect_registration(text, text, text, text, text) IS
  'The Connector and ConnectNetworkBinding for this server''s device key, as YAML documents for datumctl apply; creates the key on first use';

CREATE FUNCTION pg_connect_configure_from(binding jsonb) RETURNS inet
LANGUAGE plpgsql VOLATILE PARALLEL UNSAFE
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    st jsonb := binding->'status';
    ready jsonb;
    generation bigint;
    observed bigint;
    transport text;
    authority text := st#>>'{transport,authority}';
    vpc text := st#>>'{transport,vpcSelector}';
    expected text := st#>>'{networkPlan,expectedPrefix}';
    assigned text := nullif(st->>'assignedAddress', '');
    host text;
    prefix cidr;
    addr inet;
    field record;
    got text;
    cond jsonb;
BEGIN
    IF jsonb_typeof(binding) IS DISTINCT FROM 'object' OR binding->>'kind' IS DISTINCT FROM 'ConnectNetworkBinding' THEN
        RAISE EXCEPTION 'not a ConnectNetworkBinding'
            USING ERRCODE = 'invalid_parameter_value',
                  HINT = 'Pass the output of: datumctl get connectnetworkbindings NAME -o json';
    END IF;
    -- The types register's decoder requires (helper/internal/enroll); null means absent, as there.
    FOR field IN SELECT * FROM (VALUES
            ('{metadata}', 'object'), ('{metadata,generation}', 'number'), ('{status}', 'object'),
            ('{status,observedGeneration}', 'number'), ('{status,conditions}', 'array'),
            ('{status,transport}', 'object'), ('{status,transport,type}', 'string'),
            ('{status,transport,authority}', 'string'), ('{status,transport,vpcSelector}', 'string'),
            ('{status,networkPlan}', 'object'), ('{status,networkPlan,expectedPrefix}', 'string'),
            ('{status,assignedAddress}', 'string')) AS f(path, want) LOOP
        got := jsonb_typeof(binding #> field.path::text[]);
        IF got IS DISTINCT FROM 'null' AND got IS DISTINCT FROM field.want AND got IS NOT NULL THEN
            RAISE EXCEPTION 'binding field % has JSON type %, want %', array_to_string(field.path::text[], '.'), got, field.want
                USING ERRCODE = 'invalid_parameter_value';
        END IF;
    END LOOP;
    IF jsonb_typeof(st->'conditions') = 'array' THEN
        FOR cond IN SELECT * FROM jsonb_array_elements(st->'conditions') LOOP
            IF jsonb_typeof(cond) <> 'object'
               OR EXISTS (SELECT 1 FROM unnest(ARRAY['type', 'status', 'reason', 'message']) AS k
                          WHERE jsonb_typeof(cond->k) NOT IN ('string', 'null'))
               OR jsonb_typeof(cond->'observedGeneration') NOT IN ('number', 'null') THEN
                RAISE EXCEPTION 'binding has a malformed condition' USING ERRCODE = 'invalid_parameter_value';
            END IF;
        END LOOP;
    END IF;
    IF jsonb_typeof(st->'conditions') = 'array' THEN
        SELECT c INTO ready FROM jsonb_array_elements(st->'conditions') AS c WHERE c->>'type' = 'Ready' LIMIT 1;
    END IF;
    IF ready->>'status' IS DISTINCT FROM 'True' THEN
        RAISE EXCEPTION 'binding "%" is not Ready', binding#>>'{metadata,name}'
            USING ERRCODE = 'object_not_in_prerequisite_state',
                  DETAIL = coalesce(nullif(concat_ws(': ', ready->>'reason', ready->>'message'), ''), 'It has no Ready condition yet.'),
                  HINT = 'Get the binding again once it is Ready; a new binding can take several minutes.';
    END IF;
    -- A Ready left over from before a change (a gateway move) doesn't count.
    BEGIN
        generation := coalesce((binding#>>'{metadata,generation}')::bigint, 0);
        observed := greatest(coalesce((st->>'observedGeneration')::bigint, 0),
                             coalesce((ready->>'observedGeneration')::bigint, 0));
    EXCEPTION WHEN invalid_text_representation OR numeric_value_out_of_range THEN
        RAISE EXCEPTION 'binding has an invalid generation' USING ERRCODE = 'invalid_parameter_value';
    END;
    IF generation <> 0 AND observed < generation THEN
        RAISE EXCEPTION 'binding "%" is Ready for an older version of its spec', binding#>>'{metadata,name}'
            USING ERRCODE = 'object_not_in_prerequisite_state',
                  HINT = 'Get the binding again once its status catches up.';
    END IF;
    transport := st#>>'{transport,type}';
    IF coalesce(transport, '') NOT IN ('', 'masque.connect.datum.net/v1') THEN
        RAISE EXCEPTION 'binding transport type "%" is not MASQUE', transport USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF coalesce(authority, '') = '' OR coalesce(vpc, '') = '' OR coalesce(expected, '') = '' THEN
        RAISE EXCEPTION 'Ready binding lacks transport.authority, transport.vpcSelector or networkPlan.expectedPrefix'
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    BEGIN
        prefix := network(expected::inet);
    EXCEPTION WHEN invalid_text_representation THEN
        prefix := NULL;
    END;
    IF prefix IS NULL OR family(prefix) <> 6 OR masklen(prefix) > 127 THEN
        RAISE EXCEPTION 'networkPlan.expectedPrefix "%" is not an IPv6 prefix', expected USING ERRCODE = 'invalid_parameter_value';
    END IF;
    -- The helper signs its token for the gateway's host name, so connect-go refuses
    -- an IP address there. Its host is what Go's net.SplitHostPort gives.
    host := CASE WHEN authority LIKE '[%' THEN substring(authority FROM '^\[([^]]*)\]')
                 WHEN length(authority) - length(replace(authority, ':', '')) = 1 THEN split_part(authority, ':', 1)
                 ELSE authority END;
    BEGIN
        IF family(host::inet) IS NOT NULL THEN
            RAISE EXCEPTION 'transport.authority "%" is an IP address', authority
                USING ERRCODE = 'invalid_parameter_value',
                      HINT = 'A Connector key needs the gateway''s host name.';
        END IF;
    EXCEPTION WHEN invalid_text_representation THEN
        NULL;
    END;
    -- Connect writes the address alone (a demand gateway, from 0.3), with /128 (a
    -- managed network), or, on the service on 2026-12-24, as the binding's /96 itself,
    -- which means the first address in it. Without it, that is the address too.
    IF assigned IS NOT NULL THEN
        BEGIN
            addr := assigned::inet;
        EXCEPTION WHEN invalid_text_representation THEN
            addr := NULL;
        END;
        IF addr IS NULL OR family(addr) <> 6 THEN
            RAISE EXCEPTION 'status.assignedAddress "%" is not an IPv6 address', assigned USING ERRCODE = 'invalid_parameter_value';
        END IF;
        IF masklen(addr) = 128 AND NOT addr <<= prefix THEN
            RAISE EXCEPTION 'status.assignedAddress % is not in networkPlan.expectedPrefix %', host(addr), prefix
                USING ERRCODE = 'invalid_parameter_value';
        ELSIF masklen(addr) < 128 AND network(addr) IS DISTINCT FROM prefix THEN
            RAISE EXCEPTION 'status.assignedAddress "%" is neither an address nor networkPlan.expectedPrefix %', assigned, prefix
                USING ERRCODE = 'invalid_parameter_value';
        ELSIF masklen(addr) < 128 THEN
            addr := NULL;
        END IF;
    END IF;
    PERFORM @extschema@.pg_connect_configure(authority => authority, vpc => vpc);
    RETURN coalesce(addr, set_masklen(prefix::inet + 1, 128));
END
$$;
COMMENT ON FUNCTION pg_connect_configure_from(jsonb) IS
  'Set the gateway and gVPC from a Ready ConnectNetworkBinding, as datumctl get -o json prints it; returns the device''s address';

REVOKE ALL ON FUNCTION pg_connect_registration(text, text, text, text, text), pg_connect_configure_from(jsonb) FROM PUBLIC;
