package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Identity's actions (design decision AU3). The refusal Identity S0 records and the five patient
// sign-in facts of S1 are declared here; the staff, doctor and support-grant actions are added by
// the steps that record them, each with the pull request that writes the code, so an action is
// never in the catalogue before anything can use it.
var (
	// IdentityAuthzRefused: Identity's Authz refused a request. It is written as a DENIED entry by
	// RecordDenied, on its own connection, so it survives the rollback of the refused request. The
	// reason holds the name of the permission that was refused (a catalogue key such as
	// consult.clinical.read, never free text) and the subject is what it was asked about. It is a
	// SECURITY entry: best effort, so a failure to write it never turns a refusal into an error.
	//
	// The subject kinds are Identity's resource kinds; internal/wiring has a test that keeps the two
	// lists equal.
	IdentityAuthzRefused = define("identity", "authz.refused", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Reason:   domain.ReasonRequired,
		Subjects: []string{"clinic", "patient", "consult", "thread", "payment", "user", "platform"},
	})

	// The patient sign-in facts (S1) are all SECURITY entries, so a failure to write one is logged
	// and never fails the sign-in. Nobody is identified before a code is right, so the actor of the
	// entries made before that is a PATIENT whose id is the code's challenge (or the request, when
	// there is no challenge): the id says which attempt it was and claims nothing more. After a
	// right code it is the session. No entry holds a phone number, an address, a code or a cookie:
	// the subject is an id, and the one reason (a limit's scope, a reason for ending sessions) is a
	// fixed word from a closed list.

	// IdentityOTPRequested: a code was asked for and handed to Messaging. The subject is the
	// challenge. It is recorded for every number alike, known to the system or not.
	IdentityOTPRequested = define("identity", "otp.requested", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Subjects: []string{"challenge"}, SubjectRequired: true,
	})

	// IdentityLoginSucceeded: a right code opened a phone-verified session. The subject is the
	// session, and from here on the session is the actor.
	IdentityLoginSucceeded = define("identity", "login.succeeded", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Subjects: []string{"session"}, SubjectRequired: true,
	})

	// IdentityLoginFailed: a code did not work, for whatever reason (the patient is never told
	// which, and neither is the trail). The subject is the challenge when the phone had one.
	IdentityLoginFailed = define("identity", "login.failed", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Subjects: []string{"challenge"},
	})

	// IdentitySessionRevoked: someone ended a patient's sessions from outside (a phone change, a
	// merge of two records, an admin, support). The subject is the patient; the reason is one of
	// Identity's closed list of reasons, in capitals.
	IdentitySessionRevoked = define("identity", "session.revoked", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity, Reason: domain.ReasonRequired,
		Subjects: []string{"patient"}, SubjectRequired: true,
	})

	// IdentityRateLimitTripped: a limit ran out (too many codes for one number, too many from one
	// address, a clinic's day of codes, too many dates of birth). Written once an hour for each
	// limit and key, so a flood is one entry. The reason is the limit's scope, a fixed word such as
	// otp_ip; it takes no subject, because the key behind the limit is a hash and nothing readable.
	IdentityRateLimitTripped = define("identity", "rate_limit.tripped", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity, Reason: domain.ReasonRequired,
	})

	// The staff actions of Identity S2. Sign-in facts are SECURITY entries; changes to who may do
	// what at a clinic are ADMIN entries kept as long as the clinic's records, because they are how
	// the clinic shows who held which role when. No entry holds an email address, a name, a token or
	// a cookie: the subject is an id, and the one reason is a fixed word.

	// IdentityStaffLoginSucceeded: a person signed in through Keycloak and was given a session. The
	// subject is the session; from here on the person is the actor.
	IdentityStaffLoginSucceeded = define("identity", "staff.login.succeeded", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Subjects: []string{"session"}, SubjectRequired: true,
	})

	// IdentityStaffLoginFailed: a sign-in that Keycloak accepted was refused here (no account, no
	// second factor, a bad invitation, a deactivated person). The reason is a fixed word; the person
	// is not named, because they may not be anyone Identity knows. Defined for S2 but not written
	// yet (ADR 0009).
	IdentityStaffLoginFailed = define("identity", "staff.login.failed", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity, Reason: domain.ReasonRequired,
	})

	// IdentityStaffSessionRevoked: someone ended a staff member's sessions from outside their own
	// sign-out (a role change, a removal, an admin). The subject is the person; the reason is one of
	// Identity's closed list, in capitals.
	IdentityStaffSessionRevoked = define("identity", "staff.session.revoked", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity, Reason: domain.ReasonRequired,
		Subjects: []string{"user"}, SubjectRequired: true,
	})

	// IdentityStaffInvited: an owner or admin invited someone to the clinic. The subject is the
	// invitation. (The owner's own invitation, sent when Tenancy creates the clinic, is not recorded
	// yet: the trail's write path for the platform is Tenancy S2's.)
	IdentityStaffInvited = define("identity", "staff.invited", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"invitation"}, SubjectRequired: true,
	})

	// IdentityStaffJoined: an invitation was accepted and the person became a member. The subject is
	// the person.
	IdentityStaffJoined = define("identity", "staff.joined", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"user"}, SubjectRequired: true,
	})

	// IdentityStaffRolesChanged: a member's roles or one of the two clinic switches changed. The
	// subject is the person; the reason is their highest role afterwards, in capitals.
	IdentityStaffRolesChanged = define("identity", "staff.roles_changed", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical, Reason: domain.ReasonRequired,
		Subjects: []string{"user"}, SubjectRequired: true,
	})

	// IdentityStaffRemoved: a member lost every role at the clinic. The subject is the person.
	IdentityStaffRemoved = define("identity", "staff.removed", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"user"}, SubjectRequired: true,
	})
)
