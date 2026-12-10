package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// catalogue is the list of every recordable action. Actions are added to it only by the declarations
// in this package's actions_<module>.go files, which run when the program starts: an invalid or
// duplicate definition stops the program (and every test) at once.
var catalogue = domain.NewCatalogue()

// define adds an action to the catalogue and returns its key. Call it only from the file named for
// the module that owns the action: TestActionsLiveInTheirModulesFile checks that.
func define(module, action string, d domain.Def) ActionKey {
	return catalogue.Define(module, action, d)
}
