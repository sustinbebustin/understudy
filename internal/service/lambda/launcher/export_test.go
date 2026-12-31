package launcher

import "context"

// SetCreateContext replaces how l derives the context of a create from its
// start's, so a test can end a create the daemon holds, as createTimeout
// does. Call it before Start.
func SetCreateContext(l *Launcher, derive func(context.Context) (context.Context, context.CancelFunc)) {
	l.createContext = derive
}
