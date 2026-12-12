-- +goose Up
-- A fresh owner link replaces the earlier ones (ADR 0012). An operator asks for a new link because the
-- first was lost, ran out, or went to the wrong place; the old one must stop working, or asking again
-- would leave a link nobody can account for. The two door functions void the clinic's unused OWNER
-- invitations (by moving their end to just after their start) before writing the new one. The owner role
-- gets the narrowest update right for that: one column, on OWNER invitations that have not been used.

CREATE POLICY provisioner_void ON identity.invitation FOR UPDATE TO identity_provisioner
    USING (role = 'OWNER' AND accepted_at IS NULL)
    WITH CHECK (role = 'OWNER');
GRANT UPDATE (expires_at) ON identity.invitation TO identity_provisioner;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION identity.invite_first_owner(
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
    UPDATE identity.invitation i
       SET expires_at = i.created_at + interval '1 microsecond'
     WHERE i.clinic_id = p_clinic AND i.role = 'OWNER' AND i.accepted_at IS NULL AND i.expires_at > i.created_at + interval '1 microsecond';
    INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
    VALUES (p_id, p_clinic, p_email_hash, p_email_enc, 'OWNER', p_token_hash, p_invited_by, p_expires_at, p_created_at);
    RETURN true;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION identity.reinvite_first_owner(
    p_id uuid, p_clinic uuid, p_token_hash bytea, p_invited_by uuid,
    p_created_at timestamptz, p_expires_at timestamptz)
    RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
DECLARE
    prior record;
BEGIN
    IF EXISTS (SELECT 1 FROM identity.membership m
                WHERE m.clinic_id = p_clinic AND m.role = 'OWNER' AND m.revoked_at IS NULL) THEN
        RETURN false;
    END IF;
    SELECT i.email_hash, i.email_enc INTO prior
      FROM identity.invitation i
     WHERE i.clinic_id = p_clinic AND i.role = 'OWNER'
     ORDER BY i.created_at DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'identity: the clinic has no owner invitation to issue again' USING ERRCODE = 'no_data_found';
    END IF;
    UPDATE identity.invitation i
       SET expires_at = i.created_at + interval '1 microsecond'
     WHERE i.clinic_id = p_clinic AND i.role = 'OWNER' AND i.accepted_at IS NULL AND i.expires_at > i.created_at + interval '1 microsecond';
    INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
    VALUES (p_id, p_clinic, prior.email_hash, prior.email_enc, 'OWNER', p_token_hash, p_invited_by, p_expires_at, p_created_at);
    RETURN true;
END
$$;
-- +goose StatementEnd
