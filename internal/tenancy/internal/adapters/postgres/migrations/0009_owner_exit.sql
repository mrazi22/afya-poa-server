-- +goose Up
-- Tenancy S7b: the clinic's owner starts the way out from the API. Until now only the console changed a clinic's
-- status or wrote the exit's tables; the API role could read them. The owner's routes run as the API role, so
-- it needs exactly the writes of five steps and no more:
--
--   1. close the clinic:           ACTIVE or PAST_DUE -> SUSPENDED for CLOSURE (a REAL clinic)
--   2. build the export bundle:    a bundle and a part for each module
--   3. confirm the export:         the bundle is confirmed; a clinic that is only suspended becomes ARCHIVED; the
--                                  erasure waits out 14 days of cooling-off
--   4. the history of 1 and 3, and the outbox events that tell the other modules
--
-- The API role's privileges are narrow columns, and the rest is a trigger that refuses any other change made by a
-- role that is not the console's. A bug in the API, or a stolen API connection, can then close or archive its own
-- clinic (which the owner may do anyway) and cannot reinstate, reopen, begin or finish an erasure, or touch
-- another clinic (row-level security, as everywhere).

-- The API role reads what it writes. last_error holds only the exit's own fixed sentences (never a module's text),
-- and the pages never show it.
GRANT SELECT ON tenancy.export_bundle, tenancy.export_part, tenancy.erasure TO app_role;

-- Closing and archiving change these four columns of the clinic and nothing else.
GRANT UPDATE (status, status_reason, suspended_at, archived_at) ON tenancy.clinic TO app_role;
GRANT INSERT ON tenancy.status_history TO app_role;
GRANT INSERT ON tenancy.outbox TO app_role;
GRANT USAGE, SELECT ON SEQUENCE tenancy.status_history_id_seq TO app_role;

-- The bundle: a row, then its ready state and its confirmation. Never deleted, never given another clinic.
GRANT INSERT (bundle_id, clinic_id, status, prefix, requested_by, requested_at) ON tenancy.export_bundle TO app_role;
GRANT UPDATE (status, manifest, checksum, ready_at, expires_at, confirmed_by, confirmed_at, last_error) ON tenancy.export_bundle TO app_role;
GRANT INSERT (bundle_id, clinic_id, module, status, files, attempts, last_error, updated_at) ON tenancy.export_part TO app_role;
GRANT UPDATE (status, files, attempts, last_error, updated_at) ON tenancy.export_part TO app_role;

-- The erasure: created when the clinic is archived, and moved from AWAITING_CONFIRMATION to COOLING_OFF by the
-- owner's confirmation. The steps after that (starting, finishing) are the console's alone: no column grant.
GRANT INSERT (clinic_id, status, created_at) ON tenancy.erasure TO app_role;
GRANT UPDATE (status, bundle_id, confirmed_by, confirmed_at, cooling_until) ON tenancy.erasure TO app_role;

-- Whether the role making a change is the API's side and not the console's. A superuser or the table's owner is a
-- member of both and is not held to these rules: they are for the roles the application runs as.
-- +goose StatementBegin
CREATE FUNCTION tenancy.is_owner_side() RETURNS boolean
    LANGUAGE sql STABLE
    AS $$ SELECT pg_has_role(current_user, 'app_role', 'MEMBER') AND NOT pg_has_role(current_user, 'console_role', 'MEMBER') $$;
-- +goose StatementEnd

-- A change of the clinic's status by the API role is one of two: close, or archive after the owner's confirmation.
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_owner_status() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT tenancy.is_owner_side() OR NEW.status IS NOT DISTINCT FROM OLD.status THEN
        RETURN NEW;
    END IF;
    IF OLD.kind = 'REAL' AND OLD.status IN ('ACTIVE', 'PAST_DUE') AND NEW.status = 'SUSPENDED' AND NEW.status_reason = 'CLOSURE' THEN
        RETURN NEW;
    END IF;
    IF OLD.kind = 'REAL' AND OLD.status = 'SUSPENDED' AND OLD.status_reason IN ('CLOSURE', 'NONPAYMENT') AND NEW.status = 'ARCHIVED' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'the API may only close a REAL clinic, or archive one the owner has confirmed the export of (% to % refused)', OLD.status, NEW.status
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER clinic_owner_status BEFORE UPDATE ON tenancy.clinic
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_owner_status();

-- The history rows the API writes are the same two moves and are the owner's own.
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_owner_history() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT tenancy.is_owner_side() THEN
        RETURN NEW;
    END IF;
    IF left(NEW.actor, 6) = 'owner:'
       AND ((NEW.from_status IN ('ACTIVE', 'PAST_DUE') AND NEW.to_status = 'SUSPENDED' AND NEW.reason = 'CLOSURE')
         OR (NEW.from_status = 'SUSPENDED' AND NEW.to_status = 'ARCHIVED')) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'the API may only record the owner closing or archiving the clinic'
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER status_history_owner BEFORE INSERT ON tenancy.status_history
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_owner_history();

-- The erasure the API moves is one: confirmed, and given at least the 14 days (domain.CoolingOff) before anyone may
-- begin it. Creating one starts it waiting.
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_owner_erasure() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT tenancy.is_owner_side() THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'AWAITING_CONFIRMATION' THEN
            RETURN NEW;
        END IF;
    ELSIF OLD.status = 'AWAITING_CONFIRMATION' AND NEW.status = 'COOLING_OFF'
          AND NEW.cooling_until >= NEW.confirmed_at + interval '14 days'
          AND left(NEW.confirmed_by, 6) = 'owner:' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'the API may only create an erasure that waits for confirmation, and confirm it with the full cooling-off'
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER erasure_owner BEFORE INSERT OR UPDATE ON tenancy.erasure
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_owner_erasure();

-- The bundle: the API builds one, and confirms one that is ready, once and as the owner. An expiry is the console's
-- clock's.
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_owner_bundle() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT tenancy.is_owner_side() THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'BUILDING' AND left(NEW.requested_by, 6) = 'owner:' THEN
            RETURN NEW;
        END IF;
    ELSIF NEW.confirmed_at IS DISTINCT FROM OLD.confirmed_at OR NEW.confirmed_by IS DISTINCT FROM OLD.confirmed_by THEN
        IF OLD.confirmed_at IS NULL AND OLD.status = 'READY' AND left(NEW.confirmed_by, 6) = 'owner:' THEN
            RETURN NEW;
        END IF;
    ELSIF NEW.status <> 'EXPIRED' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'the API may only build a bundle and confirm one that is ready, once'
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER export_bundle_owner BEFORE INSERT OR UPDATE ON tenancy.export_bundle
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_owner_bundle();

-- The events the API raises are the two that go with those moves (the other modules hear them), and about its own
-- clinic: the outbox has no row-level security of its own, because the relay reads every clinic's events, so what
-- the API may write there is held here.
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_owner_outbox() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT tenancy.is_owner_side() THEN
        RETURN NEW;
    END IF;
    IF NEW.clinic_id = tenancy.current_clinic() AND NEW.type IN ('clinic.suspended', 'clinic.archived') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'the API may only raise clinic.suspended or clinic.archived, about its own clinic'
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER outbox_owner BEFORE INSERT ON tenancy.outbox
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_owner_outbox();

-- +goose Down
DROP TRIGGER outbox_owner ON tenancy.outbox;
DROP TRIGGER export_bundle_owner ON tenancy.export_bundle;
DROP TRIGGER erasure_owner ON tenancy.erasure;
DROP TRIGGER status_history_owner ON tenancy.status_history;
DROP TRIGGER clinic_owner_status ON tenancy.clinic;
DROP FUNCTION tenancy.guard_owner_outbox();
DROP FUNCTION tenancy.guard_owner_bundle();
DROP FUNCTION tenancy.guard_owner_erasure();
DROP FUNCTION tenancy.guard_owner_history();
DROP FUNCTION tenancy.guard_owner_status();
DROP FUNCTION tenancy.is_owner_side();
REVOKE INSERT ON tenancy.status_history, tenancy.outbox FROM app_role;
REVOKE UPDATE (status, status_reason, suspended_at, archived_at) ON tenancy.clinic FROM app_role;
