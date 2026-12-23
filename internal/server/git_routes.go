package server

import (
	"bytes"
	"net/http"
	"strconv"

	"marginalia/internal/gitrepo"
)

// GET /api/git/status: the repository status plus the deploy key's public
// half (when the server uses one) and the autosync interval.
func (s *Server) gitStatus(w http.ResponseWriter, _ *http.Request, st *state) error {
	status, err := st.git.Status()
	if err != nil {
		return err
	}
	data, err := marshalJSON(status)
	if err != nil {
		return err
	}
	publicKey := ""
	if s.core.deployKey != "" {
		publicKey = gitrepo.PublicKey(s.core.deployKey)
	}
	extra, err := marshalJSON(struct {
		PublicKey       string  `json:"public_key"`
		AutosyncMinutes float64 `json:"autosync_minutes"`
	}{publicKey, st.settings.Git.AutosyncMinutes})
	if err != nil {
		return err
	}
	// {**git.status(), "public_key": …, "autosync_minutes": …} keeping the
	// status' key order.
	merged := extra
	if !bytes.Equal(data, []byte("{}")) {
		merged = append(append(bytes.TrimSuffix(data, []byte("}")), ','), extra[1:]...)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(merged)
	return nil
}

// POST /api/git/sync: fetch, rebase and push; every failure is a 409 with
// git's (or the conflict) message.
func (s *Server) gitSync(w http.ResponseWriter, _ *http.Request, st *state) error {
	result, err := st.git.Sync()
	if err != nil {
		return errorf(http.StatusConflict, "%s", err.Error())
	}
	writeJSON(w, http.StatusOK, result)
	return nil
}

// maxHistoryLimit is the most commits GET /api/history returns at once.
const maxHistoryLimit = 1000

// GET /api/history?path=&limit=
func (s *Server) history(w http.ResponseWriter, r *http.Request, st *state) error {
	path, err := queryParam(r, "path")
	if err != nil {
		return err
	}
	clean, err := st.vault.Clean(path)
	if err != nil {
		return err
	}
	limit := gitrepo.DefaultHistoryLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 || limit > maxHistoryLimit {
			return errorf(http.StatusUnprocessableEntity, "limit must be a number from 1 to %d", maxHistoryLimit)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": orEmpty(st.git.History(clean, limit))})
	return nil
}

// GET /api/history/version?path=&rev=: a note's content at a revision
// (404 for unknown revisions).
func (s *Server) historyVersion(w http.ResponseWriter, r *http.Request, st *state) error {
	path, err := queryParam(r, "path")
	if err != nil {
		return err
	}
	rev, err := queryParam(r, "rev")
	if err != nil {
		return err
	}
	clean, err := st.vault.Clean(path)
	if err != nil {
		return err
	}
	content, err := st.git.Show(rev, clean)
	if err != nil {
		return errorf(http.StatusNotFound, "%s", err.Error())
	}
	writeJSON(w, http.StatusOK, map[string]string{"content": content})
	return nil
}

// POST /api/history/restore {path, rev, base_etag?}: writes the content a
// note had at a revision back, byte for byte. What it replaces is committed
// first and the restored text is a commit of its own, so the restore can
// itself be undone from the history.
func (s *Server) restoreVersion(w http.ResponseWriter, r *http.Request, st *state) error {
	var body struct {
		Path     *string `json:"path"`
		Rev      *string `json:"rev"`
		BaseETag *string `json:"base_etag"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		return err
	}
	if body.Path == nil {
		return required("path")
	}
	if body.Rev == nil {
		return required("rev")
	}
	if !st.git.Enabled() {
		return errorf(http.StatusConflict, "笔记库没有启用 git 自动提交，没有可以恢复的历史版本")
	}
	clean, err := st.vault.Clean(*body.Path)
	if err != nil {
		return err
	}
	content, err := st.git.ShowBytes(*body.Rev, clean)
	if err != nil {
		return errorf(http.StatusNotFound, "%s", err.Error())
	}
	st.flush()
	result, err := st.vault.WriteNote(clean, string(content), body.BaseETag)
	if err != nil {
		return err
	}
	st.record([]string{result.Path}, "web: restore "+result.Path+" from "+(*body.Rev)[:7], true)
	writeJSON(w, http.StatusOK, result)
	return nil
}
