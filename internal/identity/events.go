package identity

// This file holds the events the identity module publishes. They are public so that other modules
// can subscribe to them. Every event carries a unique id, and a payload of ids, counts and times
// only (ADR 0003).

import (
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
)

// The event types, which are also the routing keys other modules subscribe to.
const (
	// EventCodeBudgetThreshold: a clinic has used 80 percent of the day's codes patients can use,
	// or all of them. The payload is a CodeBudgetThreshold. Messaging turns it into the clinic
	// admin's alert (UX-P2-7). Each threshold is announced once a day for each clinic.
	EventCodeBudgetThreshold = ports.EventCodeBudgetThreshold
	// EventDOBLocked: a phone has used up its five tries at a date of birth. The payload is a
	// DOBLocked and names no phone. The clinic's admin hears of it so they can help the patient.
	EventDOBLocked = ports.EventDOBLocked
	// EventAuthAnomaly: a limit that looks like guessing or abuse has run out: an address asking
	// for many codes or trying many, a date of birth locked. The payload is an AuthAnomaly. The
	// platform's alerts and Audit's unusual-access rules read it.
	EventAuthAnomaly = ports.EventAuthAnomaly
)

type (
	// CodeBudgetThreshold is the payload of EventCodeBudgetThreshold.
	CodeBudgetThreshold = domain.CodeBudgetThreshold
	// DOBLocked is the payload of EventDOBLocked.
	DOBLocked = domain.DOBLocked
	// AuthAnomaly is the payload of EventAuthAnomaly.
	AuthAnomaly = domain.AuthAnomaly
)
