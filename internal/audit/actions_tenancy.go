package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Tenancy's actions (design decision AU3): what the platform operator does in the console. They are
// PLATFORM entries of the platform's own chain, written with RecordPlatform and kept as long as
// financial records. A console action whose entry cannot be written does not happen (PLATFORM
// entries fail closed).
//
// No entry holds a name, an address or a phone number: the subject is a session or a clinic's id.
var (
	// TenancyConsoleLoginSucceeded: the operator signed in to the console with a second factor and
	// was given a session. The subject is the session.
	TenancyConsoleLoginSucceeded = define("tenancy", "console.login.succeeded", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"session"}, SubjectRequired: true,
	})

	// TenancyClinicCreateRequested: the operator asked for a clinic to be created (or, with the same
	// id, for its creation to carry on). It is written before anything is done, so a creation that
	// then fails still has its entry. The subject is the clinic.
	TenancyClinicCreateRequested = define("tenancy", "clinic.create_requested", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicSetupRun: the operator ran a clinic's setup steps again (the retry button). The
	// subject is the clinic.
	TenancyClinicSetupRun = define("tenancy", "clinic.setup_run", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicOwnerLinkIssued: the operator asked for a fresh link for a clinic's first owner and
	// was shown it. Written before the link is made. The link itself is never in the entry; the subject
	// is the clinic.
	TenancyClinicOwnerLinkIssued = define("tenancy", "clinic.owner_link_issued", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})
)

var (
	// TenancyClinicManualCheckRecorded: the operator recorded, or took back, a manual item of a clinic's
	// go-live checklist. Written in the transaction of the record. What was recorded (the item, the note,
	// the evidence) is in the clinic's manual-check history, not in the entry. The subject is the clinic.
	TenancyClinicManualCheckRecorded = define("tenancy", "clinic.manual_check_recorded", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicWentLive: the operator took a clinic out of setup, after its checks passed and with a
	// fresh second factor and the clinic's address typed. Written in the transaction of the status change.
	// The subject is the clinic.
	TenancyClinicWentLive = define("tenancy", "clinic.went_live", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicSuspended: the operator suspended a clinic for cause or incident (its mode becomes READ_ONLY),
	// with a fresh second factor and a note kept in the clinic's status history. Written in the transaction
	// of the status change. The subject is the clinic. Suspension for non-payment is the clock's and is not here.
	TenancyClinicSuspended = define("tenancy", "clinic.suspended", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicReinstated: the operator brought a clinic suspended for cause or incident back to ACTIVE.
	TenancyClinicReinstated = define("tenancy", "clinic.reinstated", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyPlatformRealDataOpened: the operator opened the real-data gate, so real clinics may go live,
	// on the lawyer's two sign-offs (kept in the setting's history) and a typed confirmation. It takes no
	// subject: the gate is the platform's.
	TenancyPlatformRealDataOpened = define("tenancy", "platform.real_data_opened", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})

	// TenancyPlatformRealDataClosed: the operator closed the real-data gate. It suspends no clinic; it
	// only stops further go-lives.
	TenancyPlatformRealDataClosed = define("tenancy", "platform.real_data_closed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})

	// TenancyPlanChanged: the operator created a plan or changed its name, price, credits or whether it is on offer. The subject is the plan; what it was and became is in the plan row and its price on every invoice already issued.
	TenancyPlanChanged = define("tenancy", "plan.changed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"plan"}, SubjectRequired: true,
	})

	// TenancyClinicBillingDaySet: the operator set the day of the month a clinic's billing cycle starts. The subject is the clinic.
	TenancyClinicBillingDaySet = define("tenancy", "clinic.billing_day_set", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicSubscriptionChanged: the operator added a plan to a clinic or changed one: the plan, an agreed price, the dates. The subject is the clinic.
	TenancyClinicSubscriptionChanged = define("tenancy", "clinic.subscription_changed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyInvoiceEdited: the operator changed the lines of a draft invoice. The subject is the invoice.
	TenancyInvoiceEdited = define("tenancy", "invoice.edited", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"invoice"}, SubjectRequired: true,
	})

	// TenancyInvoiceVoided: the operator threw a draft invoice away. The subject is the invoice.
	TenancyInvoiceVoided = define("tenancy", "invoice.voided", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"invoice"}, SubjectRequired: true,
	})

	// TenancyInvoiceIssued: the operator issued an invoice, which numbered it and made it final. One entry for each invoice of a batch, all in the transaction of the batch. The subject is the invoice.
	TenancyInvoiceIssued = define("tenancy", "invoice.issued", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"invoice"}, SubjectRequired: true,
	})

	// TenancyInvoicePaymentRecorded: the operator recorded a payment against an invoice, with a fresh second factor. The amount and reference are in the payment record. The subject is the invoice.
	TenancyInvoicePaymentRecorded = define("tenancy", "invoice.payment_recorded", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"invoice"}, SubjectRequired: true,
	})

	// TenancyInvoiceCreditNoted: the operator issued a credit note against an invoice, with a fresh second factor and a reason. The subject is the invoice.
	TenancyInvoiceCreditNoted = define("tenancy", "invoice.credit_noted", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"invoice"}, SubjectRequired: true,
	})
)

var (
	// TenancySignoffRecorded: the operator recorded someone's approval of one exact version of some
	// platform content, with a fresh second factor. What was approved (kind, reference, hash, signer, role,
	// evidence) is in the sign-off register, not in the entry. The subject is the sign-off.
	TenancySignoffRecorded = define("tenancy", "signoff.recorded", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"signoff"}, SubjectRequired: true,
	})

	// TenancyContentReleased: the operator released a version of platform content that had a sign-off for
	// exactly that version. The subject is the release, which names the sign-off it rested on.
	TenancyContentReleased = define("tenancy", "content.released", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"release"}, SubjectRequired: true,
	})

	// TenancyCountryEnabled: the operator opened a country to patients on the lawyer's sign-off. Which
	// country, and the sign-off, are in the country's history. It takes no subject: a country is not an id.
	TenancyCountryEnabled = define("tenancy", "country.enabled", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})

	// TenancyCountryDisabled: the operator closed a country to patients. It takes no subject.
	TenancyCountryDisabled = define("tenancy", "country.disabled", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})

	// TenancySettingChanged: the operator changed a platform setting other than the real-data gate (which has
	// its own entries). The key, the new value and the sign-off it rested on are in the setting's history.
	TenancySettingChanged = define("tenancy", "setting.changed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})
)

var (
	// TenancyClinicArchived: the operator sealed a suspended clinic (the clock's 90-day archive is not here:
	// it is in the status history and the clinic.archived event). The subject is the clinic.
	TenancyClinicArchived = define("tenancy", "clinic.archived", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicReopened: the operator brought an archived clinic back to ACTIVE before its erasure began.
	TenancyClinicReopened = define("tenancy", "clinic.reopened", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicExportPrepared: the operator built, or carried on building, a clinic's export bundle for
	// its owner. The subject is the clinic.
	TenancyClinicExportPrepared = define("tenancy", "clinic.export_prepared", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicErasureStarted: the operator typed the clinic's name and began its erasure, after the
	// owner's confirmed export and the cooling-off. Written in the transaction that moves the erasure to
	// ERASING. The subject is the clinic.
	TenancyClinicErasureStarted = define("tenancy", "clinic.erasure_started", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicErased: every module reported its data erased and the clinic became a tombstone. Written in
	// the transaction that does it, with TenancyKeyDestroyed. The subject is the clinic.
	TenancyClinicErased = define("tenancy", "clinic.erased", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyKeyDestroyed: the clinic's key was destroyed in the secrets store, the last step of its erasure.
	// The subject is the clinic.
	TenancyKeyDestroyed = define("tenancy", "key.destroyed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicDemoReset: the operator reset a DEMO clinic: every module erased its synthetic data. A REAL
	// clinic is refused before anything is touched. The subject is the clinic.
	TenancyClinicDemoReset = define("tenancy", "clinic.demo_reset", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})
)

// The clinic owner's own actions on the way out. They are written in the clinic's own chain (the clinic's admin may
// read them), in the transaction of the change, by the API on the owner's behalf.
var (
	// TenancyClosureRequested: the clinic's owner asked to close the clinic, which became SUSPENDED for CLOSURE. The
	// subject is the clinic.
	TenancyClosureRequested = define("tenancy", "closure.requested", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyExportCreated: the owner started the clinic's export bundle (asking again to carry on a bundle that is
	// being built is not recorded again). The subject is the clinic.
	TenancyExportCreated = define("tenancy", "export.created", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyExportConfirmed: the owner typed the clinic's name and confirmed that the export is complete; the
	// 14 days of cooling-off began. The subject is the clinic.
	TenancyExportConfirmed = define("tenancy", "export.confirmed", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})
)
