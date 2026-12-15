package engine

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

var (
	quotaPlanRe      = regexp.MustCompile(`(?i)^.{1,60}?(?:\s+plan|計劃|计划|方案)$`)
	quotaResetENRe   = regexp.MustCompile(`(?i)Weekly limit resets? on ([^\n]+)`)
	quotaResetZHRe   = regexp.MustCompile(`(?:每(?:週|周|星期)|週|周)(?:上限|限額|限额|額度|额度)(?:會|会|將|将)?(?:於|于|在)\s*([^\n]+?)\s*(?:重設|重置)`)
	quotaExtraHeadRe = regexp.MustCompile(`(?i)^(?:(?:Additional|Extra)\s+tokens|(?:額外|额外)(?:的)?(?:符元|符記|代幣|代币|令牌|憑證|凭证|tokens))`)
	quotaPctENRe     = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*%\s*(?:used\b|已(?:使)?用)`)
	quotaPctZHRe     = regexp.MustCompile(`已(?:使)?用\s*(\d+(?:\.\d+)?)\s*%`)
	quotaExtraLeftRe = regexp.MustCompile(`\(([^)]+)\)`)
	quotaNeverExpRe  = regexp.MustCompile(`(?i)Never expires|永不過期|永不过期`)
)

func parseQuotaPct(line string) (any, bool) {
	m := quotaPctENRe.FindStringSubmatch(line)
	if m == nil {
		m = quotaPctZHRe.FindStringSubmatch(line)
	}
	if m == nil {
		return nil, false
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsNaN(val) || val < 0 || val > 100 {
		return nil, false
	}
	if math.Trunc(val) == val {
		return int(val), true
	}
	return val, true
}

// ParseQuota parses English, Traditional Chinese, and Simplified Chinese usage text from muse.ai Settings.
func ParseQuota(txt string) map[string]any {
	normalized := norm.NFKC.String(txt)
	rawLines := strings.Split(strings.ReplaceAll(normalized, "\r\n", "\n"), "\n")
	lines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			lines = append(lines, ln)
		}
	}

	start := 0
	for i, ln := range lines {
		lo := strings.ToLower(ln)
		if lo == "usage" || lo == "用量" || lo == "使用量" {
			start = i + 1
			break
		}
	}
	if start < len(lines) {
		lines = lines[start:]
	} else {
		lines = nil
	}

	end := len(lines)
	for i, ln := range lines {
		lo := strings.ToLower(ln)
		if lo == "language" || lo == "语言" || lo == "語言" {
			end = i
			break
		}
	}
	lines = lines[:end]

	rawCap := len(lines)
	if rawCap > 40 {
		rawCap = 40
	}
	out := map[string]any{
		"raw": strings.Join(lines[:rawCap], "\n"),
	}

	for _, ln := range lines {
		if quotaPlanRe.MatchString(ln) {
			out["plan"] = ln
			break
		}
	}

	text := strings.Join(lines, "\n")
	if m := quotaResetENRe.FindStringSubmatch(text); m != nil {
		out["weekly_reset"] = strings.TrimSpace(m[1])
	} else if m := quotaResetZHRe.FindStringSubmatch(text); m != nil {
		out["weekly_reset"] = strings.TrimSpace(m[1])
	}

	extraAt := len(lines)
	for i, ln := range lines {
		if quotaExtraHeadRe.MatchString(ln) {
			extraAt = i
			break
		}
	}

	for _, ln := range lines[:extraAt] {
		if v, ok := parseQuotaPct(ln); ok {
			out["weekly_used_pct"] = v
			break
		}
	}
	for _, ln := range lines[extraAt:] {
		if v, ok := parseQuotaPct(ln); ok {
			out["extra_used_pct"] = v
			if m := quotaExtraLeftRe.FindStringSubmatch(ln); m != nil {
				out["extra_left"] = strings.TrimSpace(m[1])
			}
			break
		}
	}
	if quotaNeverExpRe.MatchString(text) {
		out["extra_expires"] = "never"
	}
	_, hasWeekly := out["weekly_used_pct"]
	out["found"] = hasWeekly
	return out
}

func (s *WorkerSession) clickPoint(ctx context.Context, x, y float64) {
	if s.Page == nil {
		return
	}
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		_, _ = s.Page.Send(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type":       typ,
			"x":          x,
			"y":          y,
			"button":     "left",
			"clickCount": 1,
		}, 10*time.Second)
	}
}

func (s *WorkerSession) quotaClick(ctx context.Context, expr, errMsg string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		v, _ := s.Page.JS(ctx, expr, false, 10*time.Second)
		if raw, ok := v.(string); ok && raw != "" {
			var pt struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
			}
			if json.Unmarshal([]byte(raw), &pt) == nil {
				s.clickPoint(ctx, pt.X, pt.Y)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return &MuseGenerationError{Msg: errMsg}
		}
		sleepCtx(ctx, 150*time.Millisecond)
	}
}

// Quota reads one account's usage quota in a fresh, disposable browser context.
func (s *WorkerSession) Quota(ctx context.Context, cookies map[string]string, expires map[string]int64, accountID string) (map[string]any, error) {
	s.Close()
	defer s.Close()

	if _, err := s.EnsurePage(ctx, cookies, expires, accountID); err != nil {
		return nil, err
	}
	if err := s.quotaClick(ctx, quotaSettingsJS, "找不到设置入口（Settings／設定／设置）", 8*time.Second); err != nil {
		return nil, err
	}
	if err := s.quotaClick(ctx, quotaMenuJS, "设置菜单未出现可识别的设置项", 8*time.Second); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(12 * time.Second)
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		v, _ := s.Page.JS(ctx, quotaDialogJS, false, 10*time.Second)
		txt, _ := v.(string)
		parsed := ParseQuota(txt)
		if found, _ := parsed["found"].(bool); found {
			return parsed, nil
		}
		if time.Now().After(deadline) {
			return nil, &MuseGenerationError{Msg: "额度面板未读到有效用量；旧缓存未覆盖"}
		}
		sleepCtx(ctx, 200*time.Millisecond)
	}
}
