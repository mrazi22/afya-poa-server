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
	return rls.Policy{Schemas: schemas, Exempt: rlsExempt, Global: rlsGlobal, AppendOnly: rlsAppendOnly}
}

// rlsExempt lists clinic-keyed tables that skip row-level security because workers (the outbox
// relay, the timer runner) must read them across clinics. Only queue-like tables belong here: they
// carry ids, types and times and never a name, a phone number or clinical text (ADR 0003). A module
// that adopts the outbox, inbox or timers library adds its tables, for example
//
//	{Table: "payments.outbox", Reason: "event queue: ids and times only, read by the relay across clinics"},
var rlsExempt = []rls.Entry{
	{Table: "identity.outbox", Reason: "event queue: ids, types and times only (budget thresholds and authentication anomalies), read by the relay across clinics"},
}

// rlsGlobal lists tables that hold no clinic's rows: the data belongs to the platform. For example
// tenancy.plan and tenancy.platform_setting.
var rlsGlobal = []rls.Entry{
	{Table: "identity.staff_user", Reason: "a staff member belongs to a person who may work at several clinics, not to one clinic; what they may do at each is in identity.membership, which has row-level security"},
	{Table: "identity.doctor_registration", Reason: "a doctor's professional standing (licence, KMPDC number) belongs to the person, whichever clinics they work at"},
	{Table: "identity.connected_account", Reason: "a doctor's Google link belongs to the person; the tokens themselves are in Infisical, only their path is here"},
	{Table: "identity.rate_event", Reason: "rate counters keyed by keyed hashes of a phone, an address or a clinic, limited across clinics on purpose; no names, numbers or clinic rows"},
}

// rlsAppendOnly lists tables whose rows nobody rewrites once they are written. The API role may
// not UPDATE or DELETE them, at table or column level. These tables are still clinic tables and
// follow every rule above; the list only adds the rule about rewriting.
var rlsAppendOnly = []rls.Entry{
	{Table: "audit.entry", Reason: "the audit trail: rows are added, never changed or removed (the retention job drops whole months)"},
}
