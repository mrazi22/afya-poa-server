package tenancy

// This file holds the events the tenancy module publishes. They are public so that other modules
// can subscribe to them. Every event carries a unique id.

import "github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"

// EventClinicCreated is the type of the event raised once a clinic has been created and set up: every
// module that keeps settings for a clinic creates its row on hearing it (each also falls back to safe
// code defaults, so a late event never breaks a page). The later lifecycle events (activated, past
// due, suspended, reinstated, archived, erased) join it with the steps that cause them.
const EventClinicCreated = domain.EventClinicCreated

// ClinicCreated is the payload of EventClinicCreated: ids and public facts only, no name, phone
// number or email.
type ClinicCreated = domain.ClinicCreated
