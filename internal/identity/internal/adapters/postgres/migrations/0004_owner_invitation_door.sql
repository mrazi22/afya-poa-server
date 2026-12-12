-- +goose Up
-- Tenancy S2 follow-up: how the console process invites a new clinic's first owner (ADR 0011).
--
-- The console role may not touch Identity's tables (ID15, and the lint refuses it). Setting a clinic
-- up still needs one thing in Identity that only that process does: the owner's invitation. This is
-- the third reviewed SECURITY DEFINER door, after the registry's address lookup and the sign-in's
-- list of a person's clinics. It writes one kind of row, an OWNER invitation, and only for a clinic
-- that has no active owner. It cannot read an invitation, a membership's detail or anything else.

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'identity_provisioner') THEN
        CREATE ROLE identity_provisioner;
    END IF;
    ALTER ROLE identity_provisioner NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
END
$$;
-- +goose StatementEnd
GRANT USAGE ON SCHEMA identity TO identity_provisioner;

-- One policy to read the owners (to know whether the clinic already has one) and one to write an
-- OWNER invitation. Column privileges narrow them further.
CREATE POLICY provisioner_read ON identity.membership FOR SELECT TO identity_provisioner
    USING (role = 'OWNER' AND revoked_at IS NULL);
GRANT SELECT (clinic_id, role, revoked_at) ON identity.membership TO identity_provisioner;
CREATE POLICY provisioner_invite ON identity.invitation FOR INSERT TO identity_provisioner
    WITH CHECK (role = 'OWNER');
GRANT INSERT (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
    ON identity.invitation TO identity_provisioner;

-- +goose StatementBegin
CREATE FUNCTION identity.invite_first_owner(
    p_id uuid, p_clinic uuid, p_email_hash bytea, p_email_enc bytea, p_token_hash bytea,
    p_invited_by uuid, p_created_at timestamptz, p_expires_at timestamptz)
    RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
BEGIN
    -- A clinic whose owner has joined needs no invitation; say so and write nothing.
    IF EXISTS (SELECT 1 FROM identity.membership m
                WHERE m.clinic_id = p_clinic AND m.role = 'OWNER' AND m.revoked_at IS NULL) THEN
        RETURN false;
    END IF;
    INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
    VALUES (p_id, p_clinic, p_email_hash, p_email_enc, 'OWNER', p_token_hash, p_invited_by, p_expires_at, p_created_at);
    RETURN true;
END
$$;
-- +goose StatementEnd
ALTER FUNCTION identity.invite_first_owner(uuid, uuid, bytea, bytea, bytea, uuid, timestamptz, timestamptz) OWNER TO identity_provisioner;
REVOKE ALL ON FUNCTION identity.invite_first_owner(uuid, uuid, bytea, bytea, bytea, uuid, timestamptz, timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO console_role;
GRANT EXECUTE ON FUNCTION identity.invite_first_owner(uuid, uuid, bytea, bytea, bytea, uuid, timestamptz, timestamptz) TO console_role;
COMMENT ON FUNCTION identity.invite_first_owner(uuid, uuid, bytea, bytea, bytea, uuid, timestamptz, timestamptz) IS
    'Writes the OWNER invitation of a clinic that has no active owner. The only way the console role touches Identity.';
