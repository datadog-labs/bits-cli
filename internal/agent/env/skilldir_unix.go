//go:build unix

package env

// dirOnly makes opening path fail with ENOTDIR unless it is a directory. A
// plain open of a named pipe with no writer blocks, and no context can
// interrupt it, so a --skill path replaced by one would hang discovery.
func dirOnly(path string) string {
	return path + "/"
}
