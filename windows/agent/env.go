package agent

import (
	"slices"
	"strings"
)

func getenv(env []string, name string) string {
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && sameVariable(k, name) {
			return v
		}
	}
	return ""
}

func setenv(env []string, name, value string) []string {
	if name == "" || strings.ContainsAny(name, "=\x00") || strings.Contains(value, "\x00") {
		return env
	}
	env = slices.DeleteFunc(env, func(entry string) bool {
		k, _, ok := strings.Cut(entry, "=")
		return ok && sameVariable(k, name)
	})
	return append(env, name+"="+value)
}
