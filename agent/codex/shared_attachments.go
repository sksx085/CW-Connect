package codex

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/chenhg5/cc-connect/core"
)

func prepareAppServerAttachments(ctx context.Context, remote *sharedSSHHost, workDir, prompt, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (string, []string, error) {
	if len(images)+len(files) == 0 {
		return prompt, nil, nil
	}
	if remote != nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		prompt, imagePaths, err := remote.uploadAttachments(ctx, workDir, prompt, images, files)
		if err != nil {
			return "", nil, fmt.Errorf("%w: %w", core.ErrSharedAttachmentUpload, err)
		}
		return prompt, imagePaths, nil
	}
	paths := core.SaveFilesToDisk(workDir, messageID, files)
	if len(paths) != len(files) {
		return "", nil, core.ErrSharedAttachmentUpload
	}
	prompt, imagePaths, err := stageCodexImages(workDir, core.AppendFileRefs(prompt, paths), images)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", core.ErrSharedAttachmentUpload, err)
	}
	return prompt, imagePaths, nil
}

// The archive contains only regular files whose names come from this bridge.
// The remote shell resolves the workspace before creating a private directory.
const receiveAttachments = `set -eu
umask 077
cd -P "$1"
workspace=$(pwd -P)
test ! -L .cc-connect
mkdir -p .cc-connect
cd -P .cc-connect
test "$(pwd -P)" = "${workspace%/}/.cc-connect"
test ! -L attachments
mkdir -p attachments
cd -P attachments
test "$(pwd -P)" = "${workspace%/}/.cc-connect/attachments"
mkdir "$2"
trap 'rm -rf -- "$2"' 0
/usr/bin/tar -xf - -C "$2"
trap - 0`

type appServerUpload struct {
	name string
	data []byte
}

func (h *sharedSSHHost) uploadAttachments(ctx context.Context, workDir, prompt string, images []core.ImageAttachment, files []core.FileAttachment) (string, []string, error) {
	if !path.IsAbs(workDir) || strings.ContainsAny(workDir, "\x00\r\n") {
		return "", nil, fmt.Errorf("Codex attachment workspace must be an absolute remote directory")
	}
	batch := "upload-" + rand.Text()
	destination := path.Join(workDir, ".cc-connect", "attachments", batch)
	uploads := make([]appServerUpload, 0, len(images)+len(files))
	imagePaths := make([]string, 0, len(images))
	filePaths := make([]string, 0, len(files))
	for i, image := range images {
		name := "image-" + strconv.Itoa(i+1) + codexImageExt(image.MimeType)
		uploads = append(uploads, appServerUpload{name: name, data: image.Data})
		imagePaths = append(imagePaths, path.Join(destination, name))
	}
	for i, file := range files {
		name := core.SanitizeAttachmentFileName(file.FileName)
		name = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return '_'
			}
			return r
		}, name)
		if name == "" {
			name = "attachment.bin"
		}
		name = path.Join("file-"+strconv.Itoa(i+1), name)
		uploads = append(uploads, appServerUpload{name: name, data: file.Data})
		filePaths = append(filePaths, path.Join(destination, name))
	}

	cmd := h.command(ctx, "sh -c "+shellQuote(receiveAttachments)+" sh "+shellQuote(workDir)+" "+shellQuote(batch))
	cmd.WaitDelay = 2 * time.Second
	reader, writer := io.Pipe()
	defer reader.Close()
	cmd.Stdin = reader
	written := make(chan error, 1)
	go func() {
		err := writeAttachmentArchive(writer, uploads)
		_ = writer.CloseWithError(err)
		written <- err
	}()
	err := cmd.Run()
	_ = reader.Close()
	archiveErr := <-written
	if err != nil {
		return "", nil, fmt.Errorf("upload attachments over SSH: %w", err)
	}
	if archiveErr != nil {
		return "", nil, fmt.Errorf("stream attachments: %w", archiveErr)
	}

	prompt = core.AppendFileRefs(prompt, filePaths)
	if strings.TrimSpace(prompt) == "" {
		prompt = "Please analyze the attached image(s)."
	}
	return prompt, imagePaths, nil
}

func writeAttachmentArchive(w io.Writer, uploads []appServerUpload) error {
	archive := tar.NewWriter(w)
	for _, upload := range uploads {
		if err := archive.WriteHeader(&tar.Header{
			Name: upload.name, Typeflag: tar.TypeReg, Size: int64(len(upload.data)), Mode: 0o600,
		}); err != nil {
			return err
		}
		if _, err := archive.Write(upload.data); err != nil {
			return err
		}
	}
	return archive.Close()
}
