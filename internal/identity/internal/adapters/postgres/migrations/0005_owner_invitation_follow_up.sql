-- +goose Up
-- The console shows the first owner's invitation link instead of mailing it (ADR 0012), so the operator
-- needs two more things through the same narrow owner role that 0004 made:
--
--   * identity.reinvite_first_owner: a fresh link for a clinic whose owner has not joined, for when the
--     operator closed the page or the link expired. The address is not given again (Tenancy has cleared
--     it): the new invitation copies the sealed address of the clinic's latest OWNER invitation.
--   * identity.owner_state: whether that owner has joined, is still being waited for, or the link ran out.
--     It returns a state and a time and nothing else.
--
-- Both are SECURITY DEFINER functions that the lint reviews; the policy and the column grants below are
-- what the owner role may read, and nothing outside OWNER invitations and active OWNER memberships.

CREATE POLICY provisioner_read ON identity.invitation FOR SELECT TO identity_provisioner
    USING (role = 'OWNER');
GRANT SELECT (clinic_id, role, email_hash, email_enc, expires_at, accepted_at, created_at)
    ON identity.invitation TO identity_provisioner;
GRANT SELECT (granted_at) ON identity.membership TO identity_provisioner;

-- +goose StatementBegin
CREATE FUNCTION identity.reinvite_first_owner(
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
    INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
    VALUES (p_id, p_clinic, prior.email_hash, prior.email_enc, 'OWNER', p_token_hash, p_invited_by, p_expires_at, p_created_at);
    RETURN true;
END
$$;
-- +goose StatementEnd
ALTER FUNCTION identity.reinvite_first_owner(uuid, uuid, bytea, uuid, timestamptz, timestamptz) OWNER TO identity_provisioner;
REVOKE ALL ON FUNCTION identity.reinvite_first_owner(uuid, uuid, bytea, uuid, timestamptz, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.reinvite_first_owner(uuid, uuid, bytea, uuid, timestamptz, timestamptz) TO console_role;
COMMENT ON FUNCTION identity.reinvite_first_owner(uuid, uuid, bytea, uuid, timestamptz, timestamptz) IS
    'Writes a fresh OWNER invitation for a clinic with no active owner, copying the sealed address of its latest one.';

-- +goose StatementBegin
CREATE FUNCTION identity.owner_state(p_clinic uuid)
    RETURNS TABLE (state text, at timestamptz)
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
DECLARE
    joined timestamptz;
    latest record;
BEGIN
    SELECT min(m.granted_at) INTO joined
      FROM identity.membership m
     WHERE m.clinic_id = p_clinic AND m.role = 'OWNER' AND m.revoked_at IS NULL;
    IF joined IS NOT NULL THEN
        RETURN QUERY SELECT 'JOINED'::text, joined;
        RETURN;
    END IF;
    SELECT i.expires_at, i.accepted_at INTO latest
      FROM identity.invitation i
     WHERE i.clinic_id = p_clinic AND i.role = 'OWNER'
     ORDER BY i.created_at DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RETURN QUERY SELECT 'NONE'::text, NULL::timestamptz;
    ELSIF latest.accepted_at IS NULL AND latest.expires_at > now() THEN
        RETURN QUERY SELECT 'WAITING'::text, latest.expires_at;
    ELSE
        -- Ran out, or used and the owner has since been removed: either way a fresh link is needed.
        RETURN QUERY SELECT 'EXPIRED'::text, latest.expires_at;
    END IF;
END
$$;
-- +goose StatementEnd
ALTER FUNCTION identity.owner_state(uuid) OWNER TO identity_provisioner;
REVOKE ALL ON FUNCTION identity.owner_state(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.owner_state(uuid) TO console_role;
COMMENT ON FUNCTION identity.owner_state(uuid) IS
    'JOINED, WAITING, EXPIRED or NONE for a clinic''s first owner, with a time. Reads nothing else.';
