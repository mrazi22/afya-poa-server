package wiring

import "github.com/mrazi22/afya-poa-server/internal/reviews"

// Reviews builds the reviews module with its real adapters.
func Reviews() *reviews.Module { return reviews.New() }
