package deeplink

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// handlerVersion makes existing installations register again when it
// changes. Stays at 1 until registration is on by default; bump only when the
// generated handler changes after that.
const handlerVersion = 1

// linkTerminal is empty: Windows opens bits in the default console host.
func linkTerminal() string { return "" }

// prepareHandler returns the command line that runs executable for a link,
// and the key it goes under, which only names the handler in the stamp and in
// errors.
func prepareHandler(_ context.Context, executable, _ string) (string, []byte, string, error) {
	// Windows would look a relative program up from wherever the link opens.
	if !filepath.IsAbs(executable) {
		return "", nil, "", fmt.Errorf("bits path %q is not absolute", executable)
	}
	command, err := commandLine(executable)
	if err != nil {
		return "", nil, "", err
	}
	return `HKCU\` + classesKey, []byte(command), "", nil
}

// installHandler registers command as the per-user handler of the scheme,
// then tells the shell, so programs that already run use it. Windows uses it
// as soon as it exists, so it is always the default.
//
// NOTE: a UserChoice the user picked for the scheme, or a DelegateExecute
// value another program left on the open verb, takes precedence; Bits leaves
// both alone.
func installHandler(_ context.Context, _ string, command []byte) (bool, error) {
	for _, v := range registryValues(string(command)) {
		if err := setValue(v); err != nil {
			return false, err
		}
	}
	if err := notifyShell(); err != nil {
		return false, err
	}
	return true, nil
}

const (
	shcneAssocChanged = 0x08000000
	shcnfIDList       = 0x0000
)

var shChangeNotify = windows.NewLazySystemDLL("shell32.dll").NewProc("SHChangeNotify")

// notifyShell announces that an association changed. It is a variable, like
// setValue, so tests can check the order of an install without the registry.
var notifyShell = func() error {
	// Calling a procedure that does not exist panics.
	if err := shChangeNotify.Find(); err != nil {
		return err
	}
	// SHChangeNotify returns nothing and sets no error, so none of
	// SyscallN's results mean anything.
	syscall.SyscallN(shChangeNotify.Addr(), shcneAssocChanged, shcnfIDList, 0, 0) //nolint:errcheck // nothing to check, see above
	return nil
}

// handlerPresent reports whether every value installHandler writes for
// command still holds what it wrote. A value that is missing or holds
// anything else wraps fs.ErrNotExist, so the handler is installed again.
func handlerPresent(_ string, command []byte) error {
	for _, v := range registryValues(string(command)) {
		data, err := getValue(v)
		// Another program may have rewritten a value with another type.
		if errors.Is(err, registry.ErrUnexpectedType) || (err == nil && data != v.Data) {
			return fmt.Errorf(`HKCU\%s holds another value: %w`, v.Key, fs.ErrNotExist)
		}
		// registry.ErrNotExist is ERROR_FILE_NOT_FOUND, which is
		// fs.ErrNotExist.
		if err != nil {
			return err
		}
	}
	return nil
}

func getValue(v registryValue) (data string, err error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, v.Key, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf(`open HKCU\%s: %w`, v.Key, err)
	}
	defer func() {
		if closeErr := key.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf(`close HKCU\%s: %w`, v.Key, closeErr))
		}
	}()
	data, _, err = key.GetStringValue(v.Name)
	if err != nil {
		return "", fmt.Errorf(`read HKCU\%s: %w`, v.Key, err)
	}
	return data, nil
}

// setValue's errors name the key and the Windows error only, so a failure
// that repeats reads the same and is reported once.
var setValue = func(v registryValue) (err error) {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, v.Key, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf(`open HKCU\%s: %w`, v.Key, err)
	}
	defer func() {
		if closeErr := key.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf(`close HKCU\%s: %w`, v.Key, closeErr))
		}
	}()
	if err := key.SetStringValue(v.Name, v.Data); err != nil {
		return fmt.Errorf(`write HKCU\%s: %w`, v.Key, err)
	}
	return nil
}
