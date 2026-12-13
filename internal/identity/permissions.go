package identity

import (
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

// catalogue is the list of every permission. Permissions are added to it only by the declarations
// below, which run when the program starts: an invalid or duplicate definition stops the program
// (and every test) at once.
var catalogue = authz.NewCatalogue()

func define(name string, r authz.Rule) Permission { return catalogue.Define(name, r) }

// The permissions, one per row of the design's permission table (section 4.3). Adding one is a pull
// request: who holds it, on what condition, whether it is clinical and whether it is sensitive are
// decided here, reviewed, and tested against every role in permissions_test.go. A permission in the
// design is "allowed by default" or "if granted"; "granted" is the clinic's switch on the
// membership (ID10), carried on the actor.
//
// Roles add up: a solo doctor who is owner, admin and doctor holds what each holds. The platform
// operator ("You") holds only the last permission here, and reaches a clinic only as a support
// actor inside a grant (the Support lines).
var (
	// PatientOwnRecordsUse: a patient opens their own records, pays and writes in their own thread.
	// Only a session bound to a patient (the date of birth matched), only that patient's own.
	PatientOwnRecordsUse = define("patient.own_records.use", authz.Rule{
		Doc:      "Open own records, pay, write in own thread.",
		Clinical: true,
		Patient:  true,
	})

	// ConsultClinicalRead: read the clinical content of a consult.
	ConsultClinicalRead = define("consult.clinical.read", authz.Rule{
		Doc:      "Read clinical content of assigned consults.",
		Clinical: true,
		Staff: []authz.StaffGrant{
			{Role: domain.Doctor, If: authz.AssignedActive},
			{Role: domain.Nurse, If: authz.ClinicalAccess},
		},
		Support: authz.SupportClinical,
	})

	// ReportsEarlierRead: read a patient's earlier reports at the clinic.
	ReportsEarlierRead = define("reports.earlier.read", authz.Rule{
		Doc:      "Read earlier reports at the clinic.",
		Clinical: true,
		Staff: []authz.StaffGrant{
			{Role: domain.Doctor, If: authz.ClinicWideActive},
			{Role: domain.Nurse, If: authz.ClinicalAccess},
		},
	})

	// ConsultClinicalWork: the doctor's own work on a consult.
	ConsultClinicalWork = define("consult.clinical.work", authz.Rule{
		Doc:      "Review, propose slots, run the call, report, prescribe, request tests, follow-ups.",
		Clinical: true,
		Staff:    []authz.StaffGrant{{Role: domain.Doctor, If: authz.AssignedActive}},
	})

	// ConsultMetadataRead: the state, dates and names of a consult, without its clinical content.
	ConsultMetadataRead = define("consult.metadata.read", authz.Rule{
		Doc: "Read consult metadata: state, dates, names.",
		Staff: []authz.StaffGrant{
			{Role: domain.Doctor, If: authz.Assigned},
			{Role: domain.Nurse, If: authz.Always},
			{Role: domain.Reception, If: authz.Always},
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
		Support: authz.SupportMetadata,
	})

	// ThreadLogisticsUse: read and write the LOGISTICS messages of a thread. A message's visibility
	// decides which permission applies: clinical messages are read under ConsultClinicalRead.
	ThreadLogisticsUse = define("thread.logistics.use", authz.Rule{
		Doc:     "Read and write LOGISTICS thread messages.",
		Patient: true,
		Staff: []authz.StaffGrant{
			{Role: domain.Doctor, If: authz.Assigned},
			{Role: domain.Reception, If: authz.Always},
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// ConsultVisitMarkAttended: mark a physical visit as attended.
	ConsultVisitMarkAttended = define("consult.visit.mark_attended", authz.Rule{
		Doc: "Mark a physical visit as attended.",
		Staff: []authz.StaffGrant{
			{Role: domain.Reception, If: authz.Always},
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// PaymentDecide: confirm or reject a payment, or record a refund. Sensitive.
	PaymentDecide = define("payment.decide", authz.Rule{
		Doc: "Confirm or reject payments, record refunds.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
		FreshMFA: true,
	})

	// ConsultReassign: reassign or cancel a consult, or resolve an appointment. Sensitive.
	ConsultReassign = define("consult.reassign", authz.Rule{
		Doc: "Reassign or cancel consults, resolve appointments.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
		FreshMFA: true,
	})

	// ClinicContentEdit: edit the clinic's forms, report template, test catalogue, controlled list
	// and hours.
	ClinicContentEdit = define("clinic.content.edit", authz.Rule{
		Doc: "Edit forms, report template, test catalogue, controlled list, hours.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// DoctorAvailabilityEdit: a doctor edits their own availability. The resource is the doctor.
	DoctorAvailabilityEdit = define("doctor.availability.edit", authz.Rule{
		Doc:   "A doctor edits their own availability.",
		Staff: []authz.StaffGrant{{Role: domain.Doctor, If: authz.OwnActive}},
	})

	// ClinicImagesApprove: approve the stamp and signature images.
	ClinicImagesApprove = define("clinic.images.approve", authz.Rule{
		Doc: "Approve the stamp and signature images.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// MessagingManage: send broadcasts and change the messaging settings.
	MessagingManage = define("messaging.manage", authz.Rule{
		Doc: "Send broadcasts; change messaging settings.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// RecordsExportManage: start a record export or place a legal hold. Sensitive.
	RecordsExportManage = define("records.export.manage", authz.Rule{
		Doc: "Start record exports; place legal holds.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
		FreshMFA: true,
	})

	// StaffManage: invite staff, change roles, deactivate. An admin may do it only for doctors,
	// nurses and reception (the "limited" in the design): the resource names the role being granted
	// or changed. Sensitive.
	StaffManage = define("staff.manage", authz.Rule{
		Doc: "Invite staff, change roles, deactivate (admins: not owners or admins).",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.TargetBelowAdmin},
			{Role: domain.Owner, If: authz.Always},
		},
		FreshMFA: true,
	})

	// ClinicSettingsEdit: change the clinic's settings. Only the owner for now: the design says an
	// admin is "limited" here without saying which settings (see ADR 0006).
	ClinicSettingsEdit = define("clinic.settings.edit", authz.Rule{
		Doc:   "Change clinic settings.",
		Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}},
	})

	// ClinicInsightsView: see counts, the funnel and the fees collected.
	ClinicInsightsView = define("clinic.insights.view", authz.Rule{
		Doc: "View counts, funnel and fees collected.",
		Staff: []authz.StaffGrant{
			{Role: domain.Admin, If: authz.Always},
			{Role: domain.Owner, If: authz.Always},
		},
	})

	// ClinicExitView: see where the clinic's way out stands: whether it is closing, its export bundles and the
	// erasure's state. The owner only: a clinic that is closing is the owner's decision (design 4.4).
	ClinicExitView = define("clinic.exit.view", authz.Rule{
		Doc:   "See the clinic's closure, export bundles and erasure state.",
		Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}},
	})

	// ClinicExitManage: close the clinic, build and confirm the export, download it. The owner only. Sensitive: the
	// confirmation starts the 14 days after which the clinic's records are erased for good.
	ClinicExitManage = define("clinic.exit.manage", authz.Rule{
		Doc:      "Request closure, build, confirm and download the export bundle.",
		Staff:    []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}},
		FreshMFA: true,
	})

	// PlatformAdminister: the platform operator creates clinics, sets plans, publishes templates and
	// verifies doctors. Sensitive. It belongs to no clinic, so its resource has none.
	PlatformAdminister = define("platform.administer", authz.Rule{
		Doc:      "Create clinics, set plans, publish templates, verify doctors.",
		Platform: true,
		FreshMFA: true,
	})
)
