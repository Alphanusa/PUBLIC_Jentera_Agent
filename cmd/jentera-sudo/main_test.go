package main

import (
	"strings"
	"testing"
)

func TestAsksTerminal(t *testing.T) {
	for command, want := range map[string]bool{
		"docker run --rm -it ntfy user hash": true,
		"/usr/bin/podman exec -ti db psql":   true,
		"docker run -d -it ntfy":             false,
		"docker run --detach -it ntfy":       false,
		"docker build -t ntfy .":             false,
		"grep -it docker /etc/group":         false,
		"":                                   false,
	} {
		if got := asksTerminal(strings.Fields(command)); got != want {
			t.Errorf("%q: %v", command, got)
		}
	}
}

func TestParseArgs(t *testing.T) {
	for args, want := range map[string]string{
		"-j a -s b -t -r c id -t":    "a b c true id -t",
		"-t -j a -s b -- -t":         "a b  true -t",
		"-j a -s b passwd -t":        "a b  false passwd -t",
		"-j a -s b -r -t passwd web": "a b -t false passwd web",
	} {
		jentera, session, reason, terminal, argv := parseArgs(strings.Fields(args))
		got := strings.Join([]string{jentera, session, reason, map[bool]string{true: "true", false: "false"}[terminal], strings.Join(argv, " ")}, " ")
		if got != want {
			t.Errorf("%q: %q, seharusnya %q", args, got, want)
		}
	}
}
