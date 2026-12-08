package consultation

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs,
// Subscribers, Readiness, Exporter and Eraser.
type Module struct{}

// New returns the module. Ports implemented by real adapters are passed in here.
func New() *Module { return &Module{} }
