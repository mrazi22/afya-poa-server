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
)
