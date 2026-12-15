package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"muse2api/internal/store"
)

func (s *Server) handleRenameThread(w http.ResponseWriter, r *http.Request) {
	tid := strings.TrimSpace(chi.URLParam(r, "thread_id"))
	var req ThreadRenameRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	title := strings.TrimSpace(req.Title)
	if tid == "" || tid == "new" {
		WriteError(w, r, http.StatusBadRequest, "thread_id 不能为空", nil)
		return
	}
	if title == "" {
		WriteError(w, r, http.StatusBadRequest, "title 不能为空", nil)
		return
	}

	preferred := ""
	if req.AccountID != nil {
		preferred = strings.TrimSpace(*req.AccountID)
	}
	if preferred == "" {
		preferred = s.Runner.Threads.Get(tid)
	}
	acc := s.Store.PickAccount(store.PickOptions{
		PreferredID: preferred,
		Rotate:      preferred == "",
		RecordUse:   true,
	})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	timeoutSec := 30
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	accID, _ := acc["id"].(string)
	res, err := s.safeRenameThread(
		r.Context(),
		accountCookies(acc),
		tid,
		title,
		accountCookiesExp(acc),
		time.Duration(timeoutSec)*time.Second,
		accID,
	)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	s.Runner.Threads.Remember(tid, accID)
	if res == nil {
		res = map[string]any{}
	}
	res["account_id"] = accID
	WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	preferred := strings.TrimSpace(r.URL.Query().Get("account_id"))
	timeoutSec := 30
	if r.URL.Query().Has("timeout") {
		n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("timeout")))
		if err != nil {
			WriteError(w, r, http.StatusUnprocessableEntity, "timeout must be an integer", nil)
			return
		}
		if n > 0 {
			timeoutSec = n
		}
	}

	acc := s.Store.PickAccount(store.PickOptions{
		PreferredID: preferred,
		Rotate:      preferred == "",
		RecordUse:   true,
	})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	accID, _ := acc["id"].(string)
	items, err := s.safeListApprovals(
		r.Context(),
		accountCookies(acc),
		accountCookiesExp(acc),
		time.Duration(timeoutSec)*time.Second,
		accID,
	)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	if items == nil {
		items = []map[string]any{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"account_id": accID,
		"count":      len(items),
		"pending":    items,
	})
}

func (s *Server) handleDecideApprovals(w http.ResponseWriter, r *http.Request) {
	var req ApprovalDecideRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()

	preferred := ""
	if req.AccountID != nil {
		preferred = strings.TrimSpace(*req.AccountID)
	}
	acc := s.Store.PickAccount(store.PickOptions{
		PreferredID: preferred,
		Rotate:      preferred == "",
		RecordUse:   true,
	})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	timeoutSec := 30
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	accID, _ := acc["id"].(string)
	approvalID := ""
	if req.ApprovalID != nil {
		approvalID = *req.ApprovalID
	}
	res, err := s.safeDecideApprovals(
		r.Context(),
		accountCookies(acc),
		approvalID,
		req.Decision,
		req.ExpectedMessageRevision,
		req.All,
		accountCookiesExp(acc),
		time.Duration(timeoutSec)*time.Second,
		accID,
	)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	if res == nil {
		res = map[string]any{}
	}
	res["account_id"] = accID
	WriteJSON(w, http.StatusOK, res)
}
