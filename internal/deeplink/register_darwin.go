package deeplink

import "context"

// NOTE: links are not registered on this OS yet; registering it replaces this
// file and starts handlerVersion at 1.
const handlerVersion = 0

func installHandler(context.Context, string) (bool, error) { return true, nil }
