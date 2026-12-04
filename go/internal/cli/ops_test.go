package cli

import (
	"io"
	"testing"
)

// rollout and handoff each have their own --archive: handoff's default
// must not make a plain rollout read an archive.
func TestRolloutArchiveDefaultsToWorkingTree(t *testing.T) {
	a := &app{out: io.Discard, errOut: io.Discard}
	cmd := a.tenantsCommand()
	for _, sub := range cmd.Commands() {
		got := sub.Flags().Lookup("archive").DefValue
		want := map[string]string{"rollout": "", "handoff": "provisioned-main.tar.gz"}[sub.Name()]
		if got != want {
			t.Fatalf("%s --archive default %q, want %q", sub.Name(), got, want)
		}
		if sub.Name() == "rollout" && sub.Flags().Lookup("archive").Value.String() != "" {
			t.Fatalf("rollout --archive is %q after building the command", sub.Flags().Lookup("archive").Value.String())
		}
	}
}
