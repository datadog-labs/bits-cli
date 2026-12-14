//go:build !unix

package env

// dirOnly returns path unchanged: only Unix opens can block on a named pipe.
func dirOnly(path string) string {
	return path
}
