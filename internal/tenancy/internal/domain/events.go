package domain

import "github.com/mrazi22/afya-poa-server/internal/platform/ids"

// EventClinicCreated is the type of the event that announces a new clinic. Every module that keeps
// settings for a clinic creates its row on hearing it (each also falls back to safe code defaults,
// so a late event never breaks a page).
const EventClinicCreated = "clinic.created"

// ClinicCreated is its payload. Ids and public facts only: no name, phone number or email.
type ClinicCreated struct {
	ClinicID ids.ID `json:"clinic_id"`
	Slug     string `json:"slug"`
	Kind     Kind   `json:"kind"`
	Country  string `json:"country"`
	Timezone string `json:"timezone"`
}
