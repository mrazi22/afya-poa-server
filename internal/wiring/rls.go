package wiring

import "github.com/mrazi22/afya-poa-server/internal/platform/rls"

// RLSPolicy is what tools/rlslint and the isolation tests check: the module schemas, and the two
// reviewed lists of tables that are not ordinary clinic tables.
//
// Adding a line to either list is a review decision, so each needs a reason a reviewer can
// challenge. A table with a clinic_id column that is on neither list must have forced row-level
// security (tenancy.enable_clinic_rls in its migration). A table with no clinic_id that is on
// neither list fails the check: say in the global list why it holds no clinic's rows.
func RLSPolicy() rls.Policy {
	var schemas []string
	for _, m := range Migrations() {
		schemas = append(schemas, m.Module)
	}
	return rls.Policy{Schemas: schemas, Exempt: rlsExempt, Global: rlsGlobal, AppendOnly: rlsAppendOnly, Definers: rlsDefiners}
}

// rlsExempt lists clinic-keyed tables that skip row-level security because workers (the outbox
// relay, the timer runner) must read them across clinics. Only queue-like tables belong here: they
// carry ids, types and times and never a name, a phone number or clinical text (ADR 0003). A module
// that adopts the outbox, inbox or timers library adds its tables, for example
//
//	{Table: "payments.outbox", Reason: "event queue: ids and times only, read by the relay across clinics"},
var rlsExempt = []rls.Entry{
	{Table: "tenancy.outbox", Reason: "event queue: ids, types and times only (clinic.created and the lifecycle events), read by the relay across clinics"},
	{Table: "payments.outbox", Reason: "event queue: ids, types, amounts and times only (payment.confirmed, receipt.issued, refund.requested), read by the relay across clinics"},
	{Table: "identity.outbox", Reason: "event queue: ids, types and times only (budget thresholds and authentication anomalies), read by the relay across clinics"},
}

// rlsGlobal lists tables that hold no clinic's rows: the data belongs to the platform. For example
// tenancy.plan and tenancy.platform_setting.
var rlsGlobal = []rls.Entry{
	{Table: "tenancy.slug_reserved", Reason: "words no clinic may take as its address; the platform's own list, with no clinic's data"},
	{Table: "tenancy.operator", Reason: "the people allowed to operate the platform; they belong to no clinic, and only the console role may touch the table"},
	{Table: "tenancy.console_session", Reason: "a console session (the cookie's hash, times and the operator's id); no clinic's data, and only the console role may touch the table"},
	{Table: "tenancy.console_login", Reason: "a console sign-in in flight (state hash, nonce, verifier) for ten minutes; no clinic's data, and only the console role may touch the table"},
	{Table: "tenancy.platform_setting", Reason: "a global switch or value of the platform (real_data_allowed, reviews_allowed, invoice_due_days, maintenance_banner); it belongs to no clinic; only the console role may write it, and the API role may read the key and value columns and no more"},
	{Table: "tenancy.plan", Reason: "what the platform charges: a plan (name, kind, price) belongs to no clinic, and only the console role may touch the table"},
	{Table: "tenancy.invoice_counter", Reason: "the next invoice and credit-note number of a series and year: one row per series, no clinic, console role only"},
	{Table: "tenancy.platform_setting_history", Reason: "every change of a platform setting, with who made it and the sign-offs it rested on; no clinic's data, append-only, and only the console role may read the table"},
	{Table: "tenancy.signoff", Reason: "the register of approvals of exact versions of platform content (kind, hash, signer, role, evidence); no clinic's data, append-only by trigger, written only by the console role, and the API role may read the kind and hash columns to answer RequireSignoff"},
	{Table: "tenancy.content_release", Reason: "which signed version of platform content was released and when; no clinic's data, append-only by trigger, written only by the console role"},
	{Table: "tenancy.country_policy", Reason: "which countries patients may use, each on a sign-off; no clinic's data, written only by the console role, and the API role may read the country and allowed columns to answer OpenCountries"},
	{Table: "tenancy.country_policy_history", Reason: "every change of a country's policy, with the sign-off and who made it; no clinic's data, append-only by trigger, console role only"},
	{Table: "identity.staff_user", Reason: "a staff member belongs to a person who may work at several clinics, not to one clinic; what they may do at each is in identity.membership, which has row-level security"},
	{Table: "identity.doctor_registration", Reason: "a doctor's professional standing (licence, KMPDC number) belongs to the person, whichever clinics they work at"},
	{Table: "identity.connected_account", Reason: "a doctor's Google link belongs to the person; the tokens themselves are in Infisical, only their path is here"},
	{Table: "identity.staff_session", Reason: "a staff session belongs to the person and is found by its cookie's hash before any clinic is known; it holds hashes, times and the id of the clinic chosen, no clinic's data"},
	{Table: "identity.staff_login", Reason: "a sign-in in flight (state hash, nonce, verifier) lives ten minutes before any clinic or person is known; no clinic's data"},
	{Table: "identity.rate_event", Reason: "rate counters keyed by keyed hashes of a phone, an address or a clinic, limited across clinics on purpose; no names, numbers or clinic rows"},
}

// rlsAppendOnly lists tables whose rows nobody rewrites once they are written. The API role may
// not UPDATE or DELETE them, at table or column level. These tables are still clinic tables and
// follow every rule above; the list only adds the rule about rewriting.
var rlsAppendOnly = []rls.Entry{
	{Table: "tenancy.status_history", Reason: "what happened to each clinic's status, and who did it: rows are added, never changed or removed"},
	{Table: "tenancy.invoice_payment", Reason: "money the operator recorded against an invoice: written once, never edited or removed; a mistaken one is reversed by a credit note"},
	{Table: "tenancy.credit_note", Reason: "the only correction to an issued invoice: written once, numbered, never edited or removed"},
	{Table: "tenancy.invoice_milestone", Reason: "which late-payment reminders were raised for an invoice, so each is raised once: written once"},
	{Table: "tenancy.manual_check_history", Reason: "every record the operator made of a clinic's manual go-live item, and who and when: rows are added, never changed or removed"},
	{Table: "payments.payment_event", Reason: "the money history of each payment (who, what, when, with what evidence): rows are added, never changed or removed; a mistake is corrected by a refund and a note"},
	{Table: "audit.entry", Reason: "the audit trail: rows are added, never changed or removed (the retention job drops whole months)"},
}

// rlsDefiners lists the SECURITY DEFINER functions in module schemas. Such a function runs with its
// owner's rights and so skips row-level security: each is a door, and each needs a reason.
var rlsDefiners = []rls.Entry{
	{Table: "tenancy.resolve_slug", Reason: "finds a clinic from the exact address in its link before any clinic context exists; owned by a role that can read six public columns of the registry, answers for one slug and cannot list"},
	{Table: "audit.record_platform", Reason: "writes an entry in the platform's own chain (the nil clinic) for the console, which has no right on the audit schema; owned by a role that can only insert rows of that chain, fixes the clinic, the actor's kind and the category itself, and reads nothing"},
	{Table: "identity.clinics_of", Reason: "lists the clinics where one person holds a role, before they have chosen a clinic; owned by a role that can read four columns of the memberships, answers for one person and cannot list anyone else"},
	{Table: "identity.invite_first_owner", Reason: "writes the OWNER invitation of a clinic with no active owner, for the console process, whose role has no right on Identity's tables; owned by a role that can insert OWNER invitations, move the end of an unused one (so a fresh link replaces the old) and read only OWNER invitations and the active owners, and nothing else"},
	{Table: "identity.reinvite_first_owner", Reason: "writes a fresh OWNER invitation for a clinic with no active owner, copying the sealed address of its latest one, for the console process; same owner role as invite_first_owner, which may read OWNER invitations and active OWNER memberships and insert OWNER invitations, and nothing else"},
	{Table: "identity.owner_state", Reason: "tells the console whether a clinic's first owner has joined, is awaited or ran out of time: a state and a time; same owner role, which reads only OWNER invitations and active OWNER memberships and writes nothing"},
}
