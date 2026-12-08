package wiring

import "github.com/mrazi22/afya-poa-server/internal/consultation"

// Consultation builds the consultation module with its real adapters.
func Consultation() *consultation.Module { return consultation.New() }
