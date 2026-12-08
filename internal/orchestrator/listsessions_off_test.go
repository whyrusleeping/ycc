package orchestrator

import (
	"context"
	"strings"
	"testing"
)

// With session coordination off and nothing to list, list_sessions answers
// with a plain informational result, not an error-looking one.
func TestListSessionsCoordinationOffIsInformational(t *testing.T) {
	d := depsFor(t)
	d.ListSessions = func(string) (string, error) { return "", ErrCoordinationDisabled }
	for _, args := range []map[string]any{{}, {"path": "README.md"}} {
		res, err := listSessions(d).Call(context.Background(), args)
		if err != nil || res.IsError || !strings.HasPrefix(res.Content, "Session coordination is off") ||
			!strings.Contains(res.Content, "not an error") {
			t.Fatalf("list_sessions %v = %+v (err=%v)", args, res, err)
		}
	}
}
