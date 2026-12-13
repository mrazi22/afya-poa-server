package fake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Module is a module in the exit that holds some data per clinic: it writes it as parts when asked to export
// and removes it when asked to erase. It checks the proof it is given, as a real module must.
type Module struct {
	name string

	mu         sync.Mutex
	data       map[ids.ID]map[string]string
	exportErr  error
	eraseErr   error
	exports    int
	erases     int
	proofs     []ports.ErasureProof
	panicErase bool
}

// NewModule returns a module with the given name and no data.
func NewModule(name string) *Module { return &Module{name: name, data: map[ids.ID]map[string]string{}} }

// Participant returns the module as the exit sees it.
func (m *Module) Participant() ports.Participant {
	return ports.Participant{Name: m.name, Exporter: m, Eraser: m}
}

// Hold gives the module a part of data for a clinic.
func (m *Module) Hold(clinic ids.ID, part, content string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data[clinic] == nil {
		m.data[clinic] = map[string]string{}
	}
	m.data[clinic][part] = content
}

// Data returns what the module still holds for the clinic.
func (m *Module) Data(clinic ids.ID) map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range m.data[clinic] {
		out[k] = v
	}
	return out
}

// FailExport and FailErase make the next calls fail until they are called with nil.
func (m *Module) FailExport(err error) { m.mu.Lock(); defer m.mu.Unlock(); m.exportErr = err }
func (m *Module) FailErase(err error)  { m.mu.Lock(); defer m.mu.Unlock(); m.eraseErr = err }

// PanicErase makes EraseClinic panic, as a module with a bug would.
func (m *Module) PanicErase(on bool) { m.mu.Lock(); defer m.mu.Unlock(); m.panicErase = on }

// Exports and Erases count the calls; Proofs are the proofs the erasures came with.
func (m *Module) Exports() int { m.mu.Lock(); defer m.mu.Unlock(); return m.exports }
func (m *Module) Erases() int  { m.mu.Lock(); defer m.mu.Unlock(); return m.erases }
func (m *Module) Proofs() []ports.ErasureProof {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.proofs)
}

// ExportClinic implements ports.ClinicExporter.
func (m *Module) ExportClinic(ctx context.Context, clinic ids.ID, w ports.BundleWriter) error {
	m.mu.Lock()
	m.exports++
	err := m.exportErr
	parts := map[string]string{}
	for k, v := range m.data[clinic] {
		parts[k] = v
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(parts))
	for k := range parts {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, n := range names {
		if err := w.WritePart(ctx, n, strings.NewReader(parts[n])); err != nil {
			return err
		}
	}
	return nil
}

// EraseClinic implements ports.ClinicEraser. It refuses an order without a proof of a known kind for this clinic.
func (m *Module) EraseClinic(_ context.Context, clinic ids.ID, p ports.ErasureProof) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.erases++
	m.proofs = append(m.proofs, p)
	if m.panicErase {
		panic("a bug in the module")
	}
	if m.eraseErr != nil {
		return m.eraseErr
	}
	if p.Clinic != clinic || (p.Kind != ports.EraseClinic && p.Kind != ports.EraseDemo) || p.By == "" {
		return fmt.Errorf("%s: the order to erase has no valid proof", m.name)
	}
	delete(m.data, clinic)
	return nil
}
