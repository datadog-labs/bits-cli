package deeplink

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// classesKey is the scheme's key under HKEY_CURRENT_USER. Windows merges
// Software\Classes there over the machine's, so a per-user handler needs no
// administrator rights.
const classesKey = `Software\Classes\` + scheme

// registryValue is a string value under HKEY_CURRENT_USER. An empty Name is
// the key's default value.
type registryValue struct {
	Key  string
	Name string
	Data string
}

// registryValues register command, from commandLine, as the scheme's URL
// handler. The command comes first, so an install cut short never advertises
// a scheme it cannot run.
//
// NOTE: there is no DefaultIcon because bits has no icon resource.
func registryValues(command string) []registryValue {
	return []registryValue{
		{Key: classesKey + `\shell\open\command`, Data: command},
		{Key: classesKey, Data: "URL:Bits CLI"},
		{Key: classesKey, Name: "URL Protocol"},
	}
}

// commandLine runs executable directly, without a shell, so characters such
// as ; & | ^ in a link are inert. The -- makes every piece of a link that
// breaks out of its quotes positional, so it cannot set a flag and fails the
// one-argument check instead.
func commandLine(executable string) (string, error) {
	if !utf8.ValidString(executable) {
		return "", fmt.Errorf("bits path %q is not valid UTF-8", executable)
	}
	if strings.IndexFunc(executable, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("bits path %q contains control characters", executable)
	}
	// A quote would end the program name early, and the shell replaces
	// placeholders such as %1, %* and %L anywhere in the command.
	if strings.ContainsAny(executable, `"%`) {
		return "", fmt.Errorf("bits path %q contains \" or %%, which a Windows link handler cannot run", executable)
	}
	return `"` + executable + `" deep-link -- "%1"`, nil
}
