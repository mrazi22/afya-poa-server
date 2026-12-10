package domain

import (
	"strings"
	"time"
)

// A Step is one stage of creating a clinic (design D3, section 6.4). Each can be repeated safely.
type Step string

// The steps, in the order they run. Later steps of the design (the clinic's first subscription and
// setup invoice, the checklist rows) join the list when their modules exist; a clinic created before
// then gets the new rows the next time its steps are run.
const (
	// StepRegistry: the clinic's row exists. It is done the moment the clinic is created.
	StepRegistry Step = "registry"
	// StepKey: the clinic's first key exists in the secrets store and is recorded as active.
	StepKey Step = "key"
	// StepIdentity: Identity has the clinic's organisation and has sent the owner's invitation.
	StepIdentity Step = "identity"
	// StepAnnounce: clinic.created is on the outbox, once.
	StepAnnounce Step = "announce"
)

// Steps is the order they run in.
var Steps = []Step{StepRegistry, StepKey, StepIdentity, StepAnnounce}

// A StepStatus is where a step stands.
type StepStatus string

// The statuses of a step.
const (
	StepPending StepStatus = "PENDING"
	StepDone    StepStatus = "DONE"
	StepFailed  StepStatus = "FAILED"
)

// A StepState is one row of the saga as the console shows it.
type StepState struct {
	Step      Step
	Status    StepStatus
	Attempts  int
	LastError string // what failed, truncated; never a key
	UpdatedAt time.Time
}

// MaxStepError is the longest error text kept for a failed step.
const MaxStepError = 500

// ShortError returns text fit to keep with a failed step: valid UTF-8 without NUL bytes (the
// database refuses both), cut to MaxStepError bytes on a character boundary.
func ShortError(text string) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "?"), "\x00", "")
	if len(text) <= MaxStepError {
		return text
	}
	cut := MaxStepError
	for cut > 0 && !isRuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// Provisioned reports whether every step in steps that this code knows about is done. A step the
// code knows but the clinic has no row for counts as not done.
func Provisioned(steps []StepState) bool {
	done := map[Step]bool{}
	for _, s := range steps {
		done[s.Step] = s.Status == StepDone
	}
	for _, s := range Steps {
		if !done[s] {
			return false
		}
	}
	return true
}
