package cmd

import (
	"testing"

	pkg_flags "github.com/Aone2233/nekomari/agent/cmd/flags"
)

func TestWebSshKeystrokesFlagIsOptIn(t *testing.T) {
	flag := RootCmd.PersistentFlags().Lookup("web-ssh-exit-keystrokes")
	if flag == nil {
		t.Fatal("--web-ssh-exit-keystrokes is not registered")
	}
	if flag.DefValue != "false" {
		t.Fatalf("--web-ssh-exit-keystrokes must default to false, got %q", flag.DefValue)
	}
	if (&pkg_flags.Config{}).WebSshKeystrokes {
		t.Fatal("Config.WebSshKeystrokes must default to false")
	}
}
