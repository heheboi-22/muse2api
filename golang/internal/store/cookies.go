package store

import (
	"math"
	"strconv"
	"time"
)

const (
	OneTapCookie = "__Host-hatch_one_tap"
	DeviceCookie = "hatch_native_auth_device"

	SessRenewThreshold   = 15 * 86400
	DeviceRenewThreshold = 15 * 86400
	OneTapRenewThreshold = 30 * 86400
	VMLTTL               = 2 * 86400
)

var EssentialCookies = []string{"hatch_sess"}

var EphemeralAuthCookies = map[string]struct{}{
	"hatch_native_auth_csrf":                {},
	"hatch_native_auth_state":               {},
	"hatch_native_auth_temp":                {},
	"hatch_native_auth_save_login":          {},
	"hatch_native_auth_provider_sso":        {},
	"hatch_native_auth_provider_disclosure": {},
	"hatch_native_auth_provider_completion": {},
	"oauth_csrf_token":                      {},
	"hatch_post_login_oauth_url":            {},
}

func IsEphemeralAuthCookie(name string) bool {
	_, ok := EphemeralAuthCookies[name]
	return ok
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case float32:
		return int64(x), true
	case string:
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(x, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int64(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func isPos(v any) bool {
	n, ok := toInt64(v)
	return ok && n > 0
}

// CleanAuthCookies removes empty values, ephemeral auth handshake cookies, and non-positive expiry timestamps.
func CleanAuthCookies(cookies map[string]string, cookiesExp map[string]int64) (map[string]string, map[string]int64) {
	ck := make(map[string]string, len(cookies))
	for k, v := range cookies {
		if v == "" || IsEphemeralAuthCookie(k) {
			continue
		}
		ck[k] = v
	}
	ce := make(map[string]int64, len(cookiesExp))
	for k, v := range cookiesExp {
		if v <= 0 || IsEphemeralAuthCookie(k) {
			continue
		}
		ce[k] = v
	}
	return ck, ce
}

// NeedsOneTapRenewal mirrors store.py needs_one_tap_renewal() 1:1.
func NeedsOneTapRenewal(cookies map[string]string, cookiesExp map[string]int64, now int64) bool {
	if cookies[OneTapCookie] == "" {
		return false
	}
	if now <= 0 {
		now = time.Now().Unix()
	}
	otExp := cookiesExp[OneTapCookie]
	if otExp > 0 && otExp <= now {
		return false
	}
	if cookies["hatch_sess"] == "" {
		return true
	}
	if sessExp := cookiesExp["hatch_sess"]; sessExp > 0 && (sessExp-now) < SessRenewThreshold {
		return true
	}
	if cookies[DeviceCookie] != "" {
		if devExp := cookiesExp[DeviceCookie]; devExp > 0 && (devExp-now) < DeviceRenewThreshold {
			return true
		}
	}
	if otExp > 0 && (otExp-now) < OneTapRenewThreshold {
		return true
	}
	return false
}

// MinExpiry mirrors store.py min_expiry() 1:1.
func MinExpiry(cookiesExp map[string]int64) *int64 {
	if len(cookiesExp) == 0 {
		return nil
	}
	var vals []int64
	for _, name := range EssentialCookies {
		if v := cookiesExp[name]; v > 0 {
			vals = append(vals, v)
		}
	}
	if len(vals) == 0 {
		for _, v := range cookiesExp {
			if v > 0 {
				vals = append(vals, v)
			}
		}
	}
	if len(vals) == 0 {
		return nil
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return &m
}

// AccountExpiry mirrors store.py account_expiry() 1:1.
func AccountExpiry(cookiesExp map[string]int64, baseTS int64) *int64 {
	var exp *int64
	if vml := cookiesExp["hatch_vml"]; vml > 0 {
		v := vml
		exp = &v
	} else if baseTS > 0 {
		v := baseTS + VMLTTL
		exp = &v
	} else {
		exp = MinExpiry(cookiesExp)
	}
	if sess := cookiesExp["hatch_sess"]; sess > 0 {
		if exp == nil || sess < *exp {
			v := sess
			exp = &v
		}
	}
	return exp
}
