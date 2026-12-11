//go:build unix

package deeplink

import "os"

// handlerPresent reports whether the handler's file is still at target.
func handlerPresent(target string, _ []byte) error {
	_, err := os.Stat(target)
	return err
}
