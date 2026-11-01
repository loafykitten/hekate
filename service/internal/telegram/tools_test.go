package telegram

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/loafykitten/hekate/service/internal/store"
)

func TestToHTML(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain & <simple>", "plain &amp; &lt;simple&gt;"},
		{"# Link your calendar", "<b>Link your calendar</b>"},
		{"## Steps ##", "<b>Steps</b>"},
		{"- Open **Settings** > Calendar", "• Open <b>Settings</b> &gt; Calendar"},
		{"  * nested", "  • nested"},
		{"1. Tap *Accounts*", "1. Tap <i>Accounts</i>"},
		{"2 * 3 * 4 stays", "2 * 3 * 4 stays"},
		{"Run `defaults read <x>`", "Run <code>defaults read &lt;x&gt;</code>"},
		{"See [Apple's guide](https://support.apple.com/x?a=1&b=2).", `See <a href="https://support.apple.com/x?a=1&amp;b=2">Apple&#39;s guide</a>.`},
		{"[not a link](javascript:alert(1))", "[not a link](javascript:alert(1))"},
		{"__bold__ and **`raw`**", "<b>bold</b> and <b>`raw`</b>"},
		{"---", "──────"},
		{"```sh\necho \"<hi>\"\n# not a heading\n```", "<pre>echo &#34;&lt;hi&gt;&#34;\n# not a heading</pre>"},
		{"```\nunclosed", "<pre>unclosed</pre>"},
	} {
		if got := toHTML(c.in); got != c.want {
			t.Errorf("toHTML(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestSplit(t *testing.T) {
	if got := split("  short  ", 100); len(got) != 1 || got[0] != "short" {
		t.Errorf("short = %q", got)
	}
	// Paragraphs stay whole and pack together up to the limit.
	para := strings.Repeat("a", 40)
	got := split(strings.Join([]string{para, para, para, para}, "\n\n"), 100)
	if len(got) != 2 || got[0] != para+"\n\n"+para || got[1] != para+"\n\n"+para {
		t.Errorf("paragraphs = %q", got)
	}
	// A code block too big to fit is closed and reopened around each cut.
	code := "```sh\n" + strings.Repeat("echo line\n", 30) + "```"
	got = split("Intro\n\n"+code, 100)
	for i, p := range got {
		if n := runeLen(p); n > 100 {
			t.Errorf("part %d is %d long", i, n)
		}
		if i > 0 && (!strings.HasPrefix(p, "```sh\n") || !strings.HasSuffix(p, "\n```")) {
			t.Errorf("part %d isn't a whole code block: %q", i, p)
		}
	}
	if got[0] != "Intro" || strings.Count(strings.Join(got, "\n"), "echo line") != 30 {
		t.Errorf("code = %q", got)
	}
	// One endless line is cut at its characters, and nothing is lost.
	long := strings.Repeat("é", 250)
	got = split(long, 100)
	if len(got) != 3 || strings.Join(got, "") != long {
		t.Errorf("long line = %d parts", len(got))
	}
}

func runTool(t *testing.T, s *Service, text string) (string, error) {
	t.Helper()
	tool := s.Tools()[0]
	args, _ := json.Marshal(map[string]string{"text": text})
	res, err := tool.Run(t.Context(), args)
	return res.Content, err
}

func TestTelegramSend(t *testing.T) {
	b := newFakeBot(t)
	s, _ := newService(t, b)
	got, err := runTool(t, s, "# iPhone calendar\n1. Open **Settings**\n2. See [the guide](https://example.com/a)")
	if err != nil || got != "Sent on Telegram." {
		t.Fatalf("%q %v", got, err)
	}
	sent := b.sent("sendMessage")
	if len(sent) != 1 || sent[0].params["parse_mode"] != "HTML" || sent[0].params["chat_id"] != float64(owner) {
		t.Fatalf("sent = %+v", sent)
	}
	if want := "<b>iPhone calendar</b>\n1. Open <b>Settings</b>\n2. See <a href=\"https://example.com/a\">the guide</a>"; sent[0].params["text"] != want {
		t.Errorf("text = %q", sent[0].params["text"])
	}

	// A long message goes out in parts.
	long := strings.Repeat(strings.Repeat("word ", 150)+"\n\n", 10)
	if got, err := runTool(t, s, long); err != nil || got != "Sent on Telegram, as 3 messages." {
		t.Errorf("long = %q %v", got, err)
	}

	// Formatting Telegram refuses goes again as plain text.
	b.mu.Lock()
	b.refuseHTML = true
	b.mu.Unlock()
	before := len(b.sent("sendMessage"))
	if got, err := runTool(t, s, "**odd** <markup>"); err != nil || got != "Sent on Telegram." {
		t.Fatalf("refused = %q %v", got, err)
	}
	sent = b.sent("sendMessage")[before:]
	if len(sent) != 2 || sent[1].params["parse_mode"] != nil || sent[1].params["text"] != "**odd** <markup>" {
		t.Errorf("plain retry = %+v", sent)
	}

	if _, err := runTool(t, s, "   "); err == nil {
		t.Error("an empty message was accepted")
	}
	if _, err := runTool(t, s, strings.Repeat("x", maxMessage+1)); err == nil || !strings.Contains(err.Error(), "shorten") {
		t.Errorf("too long = %v", err)
	}
}

func TestTelegramSendBounds(t *testing.T) {
	b := newFakeBot(t)
	s, _ := newService(t, b)
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	for i := range maxSendsDay {
		if _, err := runTool(t, s, "hi"); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if _, err := runTool(t, s, "one too many"); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("over the bound = %v", err)
	}
	if n := len(b.sent("sendMessage")); n != maxSendsDay {
		t.Errorf("sent %d", n)
	}
	now = now.Add(sendWindow)
	if _, err := runTool(t, s, "a day later"); err != nil {
		t.Errorf("after a day = %v", err)
	}
}

func TestTelegramSendNotSetUp(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	got, err := runTool(t, New(Options{Store: db}), "hi")
	if err != nil || !strings.Contains(got, "isn't set up") {
		t.Errorf("%q %v", got, err)
	}
}

func TestTelegramSendFailureSaysSo(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := New(Options{Token: token, ChatID: owner, Store: db, BaseURL: "http://127.0.0.1:1"})
	if _, err := runTool(t, s, "hi"); err == nil || !strings.Contains(err.Error(), "nothing was sent") || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("err = %v", err)
	}
}
