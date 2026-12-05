package main

import (
	"strings"
	"testing"
)

func TestGtChunks(t *testing.T) {
	long := strings.Repeat("para one line\npara two line\n\n", 200) // ~5.2KB
	chunks := gtChunks(long, gtMaxChunk)
	total := 0
	for i, c := range chunks {
		total += len(c)
		if len(c) > gtMaxChunk && i != len(chunks)-1 {
			t.Fatalf("chunk %d over limit: %d", i, len(c))
		}
	}
	if total != len(long) {
		t.Fatalf("chunks lost data: %d != %d", total, len(long))
	}
	// reassembly must preserve text
	if strings.Join(chunks, "") != long {
		t.Fatal("chunks do not reassemble to original")
	}
	// single huge line must still be split, without losing data
	oneLine := strings.Repeat("x", 4000)
	c := gtChunks(oneLine, gtMaxChunk)
	if len(c) != 3 || len(c[0]) != gtMaxChunk || len(c[2]) != 1000 || strings.Join(c, "") != oneLine {
		t.Fatalf("hard split wrong: %d chunks, lens %d/%d/%d", len(c), len(c[0]), len(c[1]), len(c[2]))
	}
}

func TestGoogleTranslate(t *testing.T) {
	if testing.Short() {
		t.Skip("network")
	}
	// The long Chinese post whose FxTwitter translation fails.
	out, err := googleTranslate("我喜欢越南人，但不代表我要美化越南\n\n最近写了不少关于越南的文章，评论区挺有意思的。", "zh", "en")
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	t.Logf("zh->en: %s", out)
	if !strings.Contains(strings.ToLower(out), "vietnam") {
		t.Fatalf("translation looks wrong: %q", out)
	}
	// Chunked path: over 1500 bytes of Chinese with newlines.
	long := strings.Repeat("这是一段中文测试文本，用来验证分块翻译。\n\n", 60)
	out2, err := googleTranslate(long, "zh", "en")
	if err != nil {
		t.Fatalf("translate long: %v", err)
	}
	t.Logf("long zh->en (%d bytes out): %.120s...", len(out2), out2)
	if len(out2) == 0 {
		t.Fatal("empty translation")
	}
}
