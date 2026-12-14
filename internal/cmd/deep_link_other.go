//go:build !windows

package cmd

var isTransientConsole = func() bool { return false }
