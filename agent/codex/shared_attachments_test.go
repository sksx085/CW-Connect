//go:build unix

package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestSharedSSHStagesImagesAndFilesOnTheSelectedHost(t *testing.T) {
	// Let the recorded SSH command run in a disposable workspace, with the
	// same stdin archive a real host receives.
	bin := t.TempDir()
	ssh := filepath.Join(bin, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nfor arg do command=$arg; done\nexec /bin/sh -c \"$command\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	remote := &sharedSSHHost{target: "fixture-host"}
	workDir := filepath.Join(t.TempDir(), "O'Brian workspace")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	images := []core.ImageAttachment{{MimeType: "image/png", Data: []byte("image fixture")}}
	files := []core.FileAttachment{
		{FileName: `a\notes.txt`, Data: []byte("first attachment")},
		{FileName: "notes.txt", Data: []byte("second attachment")},
	}
	prompt, imagePaths, err := prepareAppServerAttachments(context.Background(), remote, workDir, "inspect these", "message-1", images, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(imagePaths) != 1 || !strings.HasSuffix(imagePaths[0], ".png") {
		t.Fatalf("image paths = %#v", imagePaths)
	}
	batchDir := filepath.Dir(imagePaths[0])
	if filepath.Dir(batchDir) != filepath.Join(workDir, ".cc-connect", "attachments") {
		t.Fatalf("wrong workspace: %s", batchDir)
	}
	image, err := os.ReadFile(imagePaths[0])
	if err != nil || string(image) != "image fixture" {
		t.Fatalf("image = %q, error = %v", image, err)
	}
	for i, name := range []string{"file-1/notes.txt", "file-2/notes.txt"} {
		filePath := filepath.Join(batchDir, name)
		b, err := os.ReadFile(filePath)
		if err != nil || string(b) != string(files[i].Data) || !strings.Contains(prompt, filePath) {
			t.Fatalf("invalid staged file %s: %q (%v), prompt %q", filePath, b, err, prompt)
		}
	}

	_, _, err = prepareAppServerAttachments(context.Background(), remote, filepath.Join(workDir, "missing"), "inspect", "message-2", images, nil)
	if !errors.Is(err, core.ErrSharedAttachmentUpload) {
		t.Fatalf("missing workspace returned %v", err)
	}
}
