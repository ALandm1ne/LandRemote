package managedstate_test

import (
	"landremote/internal/managedstate"
	"landremote/internal/winsecurestore"
)

var _ managedstate.Store = (*winsecurestore.Store)(nil)
