package httpapi

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

// POST /api/files stores an upload (the Telegram bot's photos, documents,
// voice notes) in the skill workspace, where file_read, pdf_text, csv_query
// and friends can open it. POST /api/transcribe turns a voice note into text.

// maxUploadBytes matches what the Telegram Bot API lets a bot download.
const maxUploadBytes = 20 << 20

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// safeSegment reduces s to one harmless path segment.
func safeSegment(s string) string {
	s = unsafeName.ReplaceAllString(strings.TrimSpace(s), "_")
	s = strings.Trim(s, "._")
	if len(s) > 80 {
		s = s[len(s)-80:]
	}
	return s
}

// uploadPath is where an upload lands: uploads/<dir>/<unix>-<name>, every
// segment sanitised so nothing can climb out of the workspace.
func uploadPath(dir, name string, now time.Time) string {
	var segs []string
	for _, p := range strings.Split(dir, "/") {
		if s := safeSegment(p); s != "" {
			segs = append(segs, s)
		}
	}
	n := safeSegment(name)
	if n == "" {
		n = "file"
	}
	return path.Join(append(append([]string{"uploads"}, segs...), fmt.Sprintf("%d-%s", now.Unix(), n))...)
}

// readUpload reads the multipart "file" field, up to maxUploadBytes.
func readUpload(w http.ResponseWriter, r *http.Request) (name string, data []byte, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "multipart form with a file field is required: "+err.Error())
		return "", nil, false
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "file field is required")
		return "", nil, false
	}
	defer f.Close()
	data, err = io.ReadAll(io.LimitReader(f, maxUploadBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", nil, false
	}
	if len(data) > maxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file exceeds %d bytes", maxUploadBytes))
		return "", nil, false
	}
	return hdr.Filename, data, true
}

func workspaceUsed(root *os.Root) (int64, error) {
	var total int64
	err := fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total, err
}

func (d *Deps) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if d.Cfg.SkillWorkspaceDir == "" {
		writeError(w, http.StatusServiceUnavailable, "no workspace directory is configured (SKILL_WORKSPACE_DIR)")
		return
	}
	name, data, ok := readUpload(w, r)
	if !ok {
		return
	}
	if err := os.MkdirAll(d.Cfg.SkillWorkspaceDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	root, err := os.OpenRoot(d.Cfg.SkillWorkspaceDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer root.Close()
	limit := int64(d.Cfg.SkillWorkspaceMaxMB * (1 << 20))
	if limit <= 0 {
		limit = 100 << 20
	}
	used, err := workspaceUsed(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if used+int64(len(data)) > limit {
		writeError(w, http.StatusInsufficientStorage, fmt.Sprintf("workspace limit of %d bytes would be exceeded (%d used)", limit, used))
		return
	}
	p := uploadPath(r.FormValue("dir"), name, time.Now())
	if err := root.MkdirAll(path.Dir(p), 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f, err := root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(p)
		writeError(w, http.StatusInternalServerError, werr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": p, "size": len(data)})
}

func (d *Deps) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if d.STT == nil {
		writeError(w, http.StatusServiceUnavailable, "speech-to-text is not configured (STT_BASE_URL)")
		return
	}
	name, data, ok := readUpload(w, r)
	if !ok {
		return
	}
	text, err := d.STT.Transcribe(r.Context(), name, data)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "text": text})
}
