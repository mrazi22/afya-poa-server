package wiring

import "github.com/mrazi22/afya-poa-server/internal/messaging"

// Messaging builds the messaging module with its real adapters.
func Messaging() *messaging.Module { return messaging.New() }
