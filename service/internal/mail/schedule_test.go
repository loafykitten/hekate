package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/loafykitten/hekate/service/internal/approvals"
	"github.com/loafykitten/hekate/service/internal/calendar"
	"github.com/loafykitten/hekate/service/internal/store"
	"github.com/loafykitten/hekate/service/internal/telegram"
)

type testAgenda struct {
	existing []calendar.Event
	created  []calendar.EventInput
}

func (a *testAgenda) Configured() bool { return true }
func (a *testAgenda) Events(context.Context, time.Time, time.Time) ([]calendar.Event, error) {
	return a.existing, nil
}
func (a *testAgenda) Create(_ context.Context, in calendar.EventInput) (calendar.Event, error) {
	a.created = append(a.created, in)
	return calendar.Event{}, nil
}

type scheduleBot struct {
	calls   int
	text    string
	buttons [][]struct {
		Text string
		Data string `json:"callback_data"`
	}
}

func (b *scheduleBot) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	b.calls++
	if b.calls == 1 {
		return nil, errors.New("offline")
	}
	var msg struct {
		Text     string
		Keyboard struct {
			Rows [][]struct {
				Text string
				Data string `json:"callback_data"`
			} `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		return nil, err
	}
	b.text, b.buttons = msg.Text, msg.Keyboard.Rows
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":42}}`))}, nil
}

func TestScheduleFromMail(t *testing.T) {
	for _, scenario := range []string{"yes", "no", "duplicate", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Date(2030, 5, 8, 9, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			ap, err := approvals.New(approvals.Options{Store: db, Now: clock})
			if err != nil {
				t.Fatal(err)
			}
			bot := &scheduleBot{}
			tg := telegram.New(telegram.Options{Store: db, ChatID: 7, Token: "test", HTTPClient: &http.Client{Transport: bot}, Now: clock})
			agenda := &testAgenda{}
			svc, err := New(Options{Store: db, Approvals: ap, Calendar: agenda, Telegram: tg, Now: clock, Location: time.UTC})
			if err != nil {
				t.Fatal(err)
			}
			v := parseVerdicts(`[{"id":1,"category":"important","gist":"Appointment","event":{"title":"Dentist","start":"2030-05-08T14:00:00-05:00","rrule":"FREQ=DAILY"}}]`, map[int64]bool{1: true})[1]
			if v.event == nil || !svc.schedulingEnabled() {
				t.Fatal("missing suggestion")
			}
			for range 2 {
				if err := svc.proposeSchedule(ctx, pending{fromAddr: "test@example.org"}, *v.event); err != nil {
					t.Fatal(err)
				}
			}
			if svc.sendSchedules(ctx) == nil {
				t.Fatal("expected delivery failure")
			}
			for range 2 {
				if err := svc.sendSchedules(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if bot.calls != 2 || !strings.Contains(bot.text, "Dentist") || !strings.Contains(bot.text, "7:00 PM") || !strings.Contains(bot.text, "8:00 PM") || len(agenda.created) != 0 {
				t.Fatalf("before approval: %+v %+v", bot, agenda)
			}
			if len(bot.buttons) != 1 || len(bot.buttons[0]) != 2 {
				t.Fatalf("buttons: %v", bot.buttons)
			}
			var id int64
			if err := db.DB().QueryRow("SELECT id FROM approvals WHERE kind=?", KindSchedule).Scan(&id); err != nil {
				t.Fatal(err)
			}
			yes, no := bot.buttons[0][0], bot.buttons[0][1]
			if yes.Text != "Yes" || no.Text != "No" || yes.Data != fmt.Sprintf("approval:%d:once", id) || no.Data != fmt.Sprintf("approval:%d:deny", id) {
				t.Fatal(bot.buttons)
			}
			decision := approvals.DecisionOnce
			switch scenario {
			case "expired":
				now = now.Add(11 * time.Hour)
			case "no":
				decision = approvals.DecisionDeny
			case "duplicate":
				agenda.existing = []calendar.Event{{Title: "Dentist", Start: v.event.Start}}
			}
			result, err := ap.Decide(ctx, id, decision, "")
			if scenario == "expired" {
				if !errors.Is(err, approvals.ErrNotPending) {
					t.Fatalf("expired decision: %v", err)
				}
			} else if err != nil || (decision == approvals.DecisionOnce && result.Status != approvals.StatusDone) {
				t.Fatalf("decision: %+v %v", result, err)
			}
			if _, err := ap.Decide(ctx, id, approvals.DecisionOnce, ""); !errors.Is(err, approvals.ErrNotPending) {
				t.Fatal("accepted repeated tap")
			}
			if scenario == "yes" {
				if len(agenda.created) != 1 || agenda.created[0] != (calendar.EventInput{Title: "Dentist", Start: "2030-05-08T19:00:00Z", End: "2030-05-08T20:00:00Z"}) {
					t.Fatal(agenda.created)
				}
			} else if len(agenda.created) != 0 {
				t.Fatal(agenda.created)
			}
		})
	}
}

func TestScheduleDates(t *testing.T) {
	for _, c := range []candidate{{Start: "Friday"}, {Start: "2030-02-30"}, {Start: "2030-02-10T14:00:00Z", End: "2030-02-10T13:00:00Z"}} {
		if _, _, ok := c.interval(time.UTC); ok {
			t.Fatal(c)
		}
	}
	start, end, ok := (candidate{Start: "2030-02-10"}).interval(time.UTC)
	if !ok || end.Sub(start) != 24*time.Hour {
		t.Fatal(start, end)
	}
}
