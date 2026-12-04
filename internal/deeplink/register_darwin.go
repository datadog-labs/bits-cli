package deeplink

import "context"

// NOTE: links are not registered on this OS yet, and handlerVersion 0 makes
// Register do nothing; registering it replaces this file and starts
// handlerVersion at 1.
const handlerVersion = 0

func prepareHandler(string) (string, []byte, error) { return "", nil, nil }

func installHandler(context.Context, string, []byte) (bool, error) { return true, nil }
