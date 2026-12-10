package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/session"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
	"github.com/whyrusleeping/ycc/proto/ycc/v1/yccv1connect"
)

func TestProjectDigestRPC(t *testing.T) {
	ws := t.TempDir()
	today := time.Now().UTC().Format("2006-01-02")
	write := func(name, front string) {
		t.Helper()
		dir := filepath.Join(ws, "backlog")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\n" + front + "---\n\n## Description\nx\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0001-shipped.md", "id: \"0001\"\ntitle: Shipped\nstatus: done\npriority: 3\nupdated: \""+today+"\"\n")
	write("0002-ancient.md", "id: \"0002\"\ntitle: Ancient\nstatus: done\npriority: 3\nupdated: \"2020-01-01\"\n")
	write("0003-next.md", "id: \"0003\"\ntitle: Next\nstatus: todo\npriority: 3\nupdated: \""+today+"\"\n")
	write("0005-later.md", "id: \"0005\"\ntitle: Later\nstatus: todo\npriority: 3\nupdated: \"2020-01-01\"\n")
	write("0004-yours.md", "id: \"0004\"\ntitle: Buy egress\nstatus: todo\npriority: 3\nassignee: owner\nupdated: \"2020-01-01\"\n")

	mgr := session.NewManager(config.NewRegistry(nil), ws)
	defer mgr.ReclaimAll()
	_, handler := yccv1connect.NewSessionServiceHandler(New(mgr), connect.WithInterceptors(NewAuthInterceptor("secret")))
	httpServer := httptest.NewServer(RequireBearer("secret", handler))
	defer httpServer.Close()
	client := yccv1connect.NewSessionServiceClient(httpServer.Client(), httpServer.URL)
	ctx := context.Background()
	digest := func(since string) *v1.GetProjectDigestResponse {
		t.Helper()
		res, err := client.GetProjectDigest(ctx, authed(&v1.GetProjectDigestRequest{Since: since}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	markSeen := func(stamp string) string {
		t.Helper()
		res, err := client.MarkProjectDigestSeen(ctx, authed(&v1.MarkProjectDigestSeenRequest{SeenThrough: stamp}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.SeenThrough
	}

	// Before any mark the baseline is the last day: the task done today shows,
	// the one last updated in 2020 does not; the old owner task is listed.
	first := digest("")
	if !first.Changed || first.SeenThrough != "" || len(first.Completed) != 1 || first.Completed[0].Id != "0001" {
		t.Fatalf("first digest: %+v", first)
	}
	if len(first.OwnerTasks) != 1 || first.OwnerTasks[0].Id != "0004" || !first.OwnerTasks[0].Owner {
		t.Fatalf("owner tasks: %+v", first.OwnerTasks)
	}
	if first.Loop != nil {
		t.Fatalf("no loop ran, got %+v", first.Loop)
	}

	// Marking it seen hides the card; an older mark does not move it back.
	if got := markSeen(first.AsOf); got != first.AsOf {
		t.Fatalf("seen mark = %q, want %q", got, first.AsOf)
	}
	if got := markSeen("2020-01-01T00:00:00Z"); got != first.AsOf {
		t.Fatalf("seen mark moved back to %q", got)
	}
	quiet := digest("")
	if quiet.Changed || len(quiet.Completed) != 0 || quiet.Since != first.AsOf || len(quiet.OwnerTasks) != 1 {
		t.Fatalf("after mark: %+v", quiet)
	}

	// A task blocked after the mark shows; a card's own baseline still shows
	// what it showed before.
	blocked := "blocked"
	if _, err := client.UpdateTask(ctx, authed(&v1.UpdateTaskRequest{Id: "0003", Status: &blocked})); err != nil {
		t.Fatal(err)
	}
	next := digest("")
	if !next.Changed || len(next.Blocked) != 1 || next.Blocked[0].Id != "0003" || len(next.Completed) != 0 {
		t.Fatalf("after blocking: %+v", next)
	}
	if again := digest(first.Since); len(again.Completed) != 1 || len(again.Blocked) != 1 {
		t.Fatalf("card refresh with its baseline: %+v", again)
	}

	// Assigning an old task to the owner is news, though its status is not.
	markSeen(next.AsOf)
	owner := "owner"
	if _, err := client.UpdateTask(ctx, authed(&v1.UpdateTaskRequest{Id: "0005", Assignee: &owner})); err != nil {
		t.Fatal(err)
	}
	assigned := digest("")
	if !assigned.Changed || len(assigned.OwnerTasks) != 2 || assigned.OwnerTasks[0].Id != "0005" || assigned.OwnerTasks[0].ChangedAt <= next.AsOf {
		t.Fatalf("after assigning 0005 to the owner: %+v", assigned)
	}

	if _, err := client.GetProjectDigest(ctx, authed(&v1.GetProjectDigestRequest{Since: "yesterday"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad since: %v", err)
	}
}

func authed[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Authorization", "Bearer secret")
	return req
}
