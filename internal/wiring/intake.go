package wiring

import "github.com/mrazi22/afya-poa-server/internal/intake"

// Intake builds the intake module with its real adapters.
func Intake() *intake.Module { return intake.New() }
