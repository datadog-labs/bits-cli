//go:build unix

package env

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A --skill directory replaced by a named pipe with no writer must be skipped,
// not block discovery or skill reads in open.
func TestSkillDirReplacedByNamedPipe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	pipe := filepath.Join(t.TempDir(), "skills")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		run  func() error
		want error
	}{
		{"probe", func() error { return errors.Join(UnreadableSkillDirs([]string{pipe})...) }, syscall.ENOTDIR},
		{"discovery", func() error {
			_, err := NewSkills(t.TempDir(), []string{pipe}).List(context.Background())
			return err
		}, nil},
		{"load", func() error {
			_, err := registeredSkill{Name: "s", Path: filepath.Join(pipe, "s", "SKILL.md"), boundary: pipe}.load()
			return err
		}, syscall.ENOTDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- tc.run() }()
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("error = %v, want %v", err, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("blocked opening the named pipe")
			}
		})
	}
}
