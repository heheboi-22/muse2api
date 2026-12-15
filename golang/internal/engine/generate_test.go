package engine

import (
	"context"
	"strings"
	"testing"
)

func TestExtractBytesRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sess := &WorkerSession{} // nil Page: would panic if ExtractBytes failed to abort on cancelled ctx
	_, _, _, err := sess.ExtractBytes(ctx, "https://example.com/out.png", "image", 4)
	if err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if !strings.Contains(err.Error(), "取消") {
		t.Fatalf("expected cancellation error, got: %v", err)
	}
}

func TestMediaStatusAndBusyAndRefusal(t *testing.T) {
	if !MediaStatusPending("已经生成好了视频，请稍候查看") {
		t.Fatal("expected MediaStatusPending=true for positive Chinese status")
	}
	if MediaStatusPending("视频生成失败，无法提供") {
		t.Fatal("expected MediaStatusPending=false for negative Chinese status")
	}
	if !MediaStatusPending("The video is generated and ready.") {
		t.Fatal("expected MediaStatusPending=true for positive English status")
	}
	if MediaStatusPending("Could not generate the video.") {
		t.Fatal("expected MediaStatusPending=false for negative English status")
	}

	if !MediaServiceBusy("视频服务那边暂时过载了（503），请稍后再试") {
		t.Fatal("expected MediaServiceBusy=true for 503 overload")
	}
	if MediaServiceBusy("该地区不支持视频生成，服务不可用") {
		t.Fatal("expected MediaServiceBusy=false when region/policy excluded")
	}

	if got := MediaRefusalText("视频没生成成功，当前地区不支持", "video"); got == "" {
		t.Fatal("expected video refusal match")
	}
	if got := MediaRefusalText("Could not generate image due to safety", "image"); got == "" {
		t.Fatal("expected image refusal match")
	}

	if PickExt("image/webp", "", "image") != ".webp" {
		t.Fatal("PickExt webp failed")
	}
	if PickExt("", "https://example.com/a.mp4", "video") != ".mp4" {
		t.Fatal("PickExt url mp4 failed")
	}
	if PickExt("", "", "video") != ".mp4" {
		t.Fatal("PickExt fallback video failed")
	}
}
