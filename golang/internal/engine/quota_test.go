package engine

import "testing"

func TestParseQuotaEnglish(t *testing.T) {
	txt := `Account
someone@example.com
Usage
Free plan
Weekly limit resets on Sep 30
12% used
Additional tokens
Never expires
0% used (2B tokens left)
Language
English`
	got := ParseQuota(txt)
	if got["found"] != true {
		t.Fatalf("expected found=true, got %#v", got)
	}
	if got["plan"] != "Free plan" {
		t.Fatalf("plan=%v", got["plan"])
	}
	if got["weekly_reset"] != "Sep 30" {
		t.Fatalf("weekly_reset=%v", got["weekly_reset"])
	}
	if got["weekly_used_pct"] != 12 {
		t.Fatalf("weekly_used_pct=%#v", got["weekly_used_pct"])
	}
	if got["extra_used_pct"] != 0 {
		t.Fatalf("extra_used_pct=%#v", got["extra_used_pct"])
	}
	if got["extra_left"] != "2B tokens left" {
		t.Fatalf("extra_left=%v", got["extra_left"])
	}
	if got["extra_expires"] != "never" {
		t.Fatalf("extra_expires=%v", got["extra_expires"])
	}
}

func TestParseQuotaChineseAndNFKC(t *testing.T) {
	txt := `账户
用量
免费方案
每周限额将于 9月30日 重置
已使用 34.5％
额外代币
永不过期
10% 已使用 (500M 剩余)
语言
简体中文`
	got := ParseQuota(txt)
	if got["found"] != true {
		t.Fatalf("expected found=true, got %#v", got)
	}
	if got["plan"] != "免费方案" {
		t.Fatalf("plan=%v", got["plan"])
	}
	if got["weekly_reset"] != "9月30日" {
		t.Fatalf("weekly_reset=%v", got["weekly_reset"])
	}
	if got["weekly_used_pct"] != 34.5 {
		t.Fatalf("weekly_used_pct=%#v", got["weekly_used_pct"])
	}
	if got["extra_used_pct"] != 10 {
		t.Fatalf("extra_used_pct=%#v", got["extra_used_pct"])
	}
	if got["extra_expires"] != "never" {
		t.Fatalf("extra_expires=%v", got["extra_expires"])
	}
}

func TestParseQuotaPlanOnlyNotFound(t *testing.T) {
	got := ParseQuota("Usage\nFree plan\nLanguage\nEnglish")
	if got["found"] != false {
		t.Fatalf("plan label alone should have found=false, got %#v", got)
	}
}
