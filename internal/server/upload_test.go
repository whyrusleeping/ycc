package server_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

// TestUploadRPCs sends a multi-chunk file through the upload RPCs over HTTP.
func TestUploadRPCs(t *testing.T) {
	client, _, proj := newWorkstreamServer(t)
	ctx := context.Background()
	data := bytes.Repeat([]byte("abcdefgh"), 9<<17) // 9 MiB: two chunks

	begin, err := client.BeginUpload(ctx, connect.NewRequest(&v1.BeginUploadRequest{Project: "demo", FileName: "photos.zip", Size: int64(len(data))}))
	if err != nil {
		t.Fatal(err)
	}
	id, step := begin.Msg.UploadId, int(begin.Msg.MaxChunkBytes)
	for off := 0; off < len(data); off += step {
		end := min(off+step, len(data))
		if _, err := client.UploadChunk(ctx, connect.NewRequest(&v1.UploadChunkRequest{Project: "demo", UploadId: id, Offset: int64(off), Data: data[off:end]})); err != nil {
			t.Fatal(err)
		}
	}
	st, err := client.GetUpload(ctx, connect.NewRequest(&v1.GetUploadRequest{Project: "demo", UploadId: id}))
	if err != nil || st.Msg.Received != int64(len(data)) {
		t.Fatalf("GetUpload: %v, %v", st, err)
	}
	fin, err := client.FinishUpload(ctx, connect.NewRequest(&v1.FinishUploadRequest{Project: "demo", UploadId: id}))
	if err != nil {
		t.Fatal(err)
	}
	if fin.Msg.Path != ".ycc/uploads/photos.zip" || fin.Msg.Size != int64(len(data)) {
		t.Fatalf("FinishUpload: %+v", fin.Msg)
	}
	if got, err := os.ReadFile(filepath.Join(proj, fin.Msg.Path)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs: %v", err)
	}
	if _, err := client.GetUpload(ctx, connect.NewRequest(&v1.GetUploadRequest{Project: "demo", UploadId: id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("finished upload: %v", err)
	}
	if _, err := client.BeginUpload(ctx, connect.NewRequest(&v1.BeginUploadRequest{Project: "nope", FileName: "a", Size: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unknown project: %v", err)
	}
}
