// Command hekate runs the Hekate service.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/loafykitten/hekate/service/internal/agent"
	"github.com/loafykitten/hekate/service/internal/approvals"
	"github.com/loafykitten/hekate/service/internal/buildinfo"
	"github.com/loafykitten/hekate/service/internal/calendar"
	"github.com/loafykitten/hekate/service/internal/changes"
	"github.com/loafykitten/hekate/service/internal/config"
	"github.com/loafykitten/hekate/service/internal/inspect"
	"github.com/loafykitten/hekate/service/internal/jobs"
	"github.com/loafykitten/hekate/service/internal/lab"
	"github.com/loafykitten/hekate/service/internal/llm"
	"github.com/loafykitten/hekate/service/internal/logging"
	"github.com/loafykitten/hekate/service/internal/mail"
	"github.com/loafykitten/hekate/service/internal/memory"
	"github.com/loafykitten/hekate/service/internal/money"
	"github.com/loafykitten/hekate/service/internal/push"
	"github.com/loafykitten/hekate/service/internal/reflection"
	"github.com/loafykitten/hekate/service/internal/reminders"
	"github.com/loafykitten/hekate/service/internal/review"
	"github.com/loafykitten/hekate/service/internal/routines"
	"github.com/loafykitten/hekate/service/internal/server"
	"github.com/loafykitten/hekate/service/internal/store"
	"github.com/loafykitten/hekate/service/internal/tasks"
	"github.com/loafykitten/hekate/service/internal/telegram"
	"github.com/loafykitten/hekate/service/internal/threads"
	"github.com/loafykitten/hekate/service/internal/voice"
	"github.com/loafykitten/hekate/service/internal/voice/elevenlabs"
	"github.com/loafykitten/hekate/service/internal/voice/parakeet"
	"github.com/loafykitten/hekate/service/internal/weather"
	"github.com/loafykitten/hekate/service/internal/web"
)

const shutdownTimeout = 10 * time.Second

func main() {
	if err := run(); err != nil {
		// Logging may not be up yet, so fail on stderr as well.
		fmt.Fprintln(os.Stderr, "hekate: fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger, err := logging.New(cfg.DataDir, cfg.LogLevel, os.Stdout)
	if err != nil {
		return fmt.Errorf("init logging: %w", err)
	}
	defer func() { _ = logger.Close() }()
	slog.SetDefault(logger.Logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("starting",
		"version", buildinfo.Version, "commit", buildinfo.Commit, "built_at", buildinfo.BuiltAt,
		"config", cfg)

	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Voice. Nil means "not configured": replies are text-only and push-to-talk
	// reports stt_unavailable.
	var synth voice.Synthesizer
	if key := cfg.ElevenLabsAPIKey.Reveal(); key != "" {
		synth = elevenlabs.New(key, cfg.ElevenLabsVoiceID, cfg.ElevenLabsModel,
			elevenlabs.WithLogger(logger.Logger))
	}
	var stt voice.Transcriber
	if cfg.STT {
		// Downloads and loads the model in the background; push-to-talk reports
		// stt_unavailable until it's ready.
		t := parakeet.New(ctx, cfg.ModelsDir, logger.Logger)
		defer t.Close()
		stt = t
	}

	hub := server.NewHub(logger.Logger)
	defer hub.Close()

	if cfg.NeuralwattAPIKey == "" {
		logger.Warn("NEURALWATT_API_KEY is not set: she cannot answer until it is")
	}

	// Daily-life features. They emit invalidate/notify events through the hub.
	taskSvc, err := tasks.New(tasks.Options{Store: db, Location: cfg.Location, Events: hub, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build tasks: %w", err)
	}
	pushSvc, err := push.New(ctx, push.Options{Store: db, Subject: cfg.PushSubject, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build push: %w", err)
	}
	// Telegram is the second channel: reminders always go there too, any other
	// notification web push can't get to a device goes there instead, and she
	// sends things there when asked. Its approval buttons are wired up below.
	tg := telegram.New(telegram.Options{Token: cfg.TelegramBotToken.Reveal(), ChatID: cfg.TelegramChatID, Store: db, Logger: logger.Logger})
	notifier := tg.Fallback(pushSvc)
	remSvc, err := reminders.New(reminders.Options{Store: db, Location: cfg.Location, Events: hub, Push: notifier, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build reminders: %w", err)
	}
	memSvc, err := memory.New(memory.Options{Store: db, Location: cfg.Location, Events: hub, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build memory: %w", err)
	}

	// Actions that wait for the owner's say-so. Features register their kinds
	// on approvalSvc before the server starts.
	approvalSvc, err := approvals.New(approvals.Options{Store: db, Location: cfg.Location, Events: hub, Broadcast: hub, Push: notifier, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build approvals: %w", err)
	}
	tg.SetDecider(approvalSvc)

	toolList := slices.Concat(taskSvc.Tools(), remSvc.Tools(), memSvc.Tools(), tg.Tools())
	sources := []agent.Source{
		{Name: "What you know about {{tamer}}", Source: memSvc},
		{Name: "Approvals", Source: approvalSvc},
	}
	api := []func(*http.ServeMux){taskSvc.Routes, remSvc.Routes, pushSvc.Routes, memSvc.Routes, approvalSvc.Routes}

	// World tools: calendar (CalDAV), web search/read, weather.
	invalidate := func(domain string) { hub.Invalidate(domain) }
	calSvc := calendar.New(calendar.Options{
		URL: cfg.CalDAVURL, Username: cfg.CalDAVUsername, Password: cfg.CalDAVPassword,
		CalendarName: cfg.CalDAVCalendar, Location: cfg.Location, Logger: logger.Logger, OnChange: invalidate,
	})
	webSvc := web.New(web.Options{BraveAPIKey: cfg.BraveAPIKey, Logger: logger.Logger})
	weatherSvc := weather.New(weather.Options{
		Settings: db, Units: cfg.Units, Location: cfg.Location, Logger: logger.Logger, OnChange: invalidate,
	})
	toolList = slices.Concat(toolList, calSvc.Tools(), webSvc.Tools(), weatherSvc.Tools())
	sources = append(sources,
		agent.Source{Name: "Calendar", Source: calSvc},
		agent.Source{Name: "Weather at home", Source: weatherSvc},
	)
	api = append(api, calSvc.Register, webSvc.Register, weatherSvc.Register)

	// Mail: IMAP header cache, sweep and classification. Trashing, unsubscribing,
	// new rules and bulk changes go through approvals.
	llmClient := llm.New(llm.Config{
		BaseURL: cfg.NeuralwattBaseURL,
		APIKey:  cfg.NeuralwattAPIKey.Reveal(),
		Logger:  logger.Logger,
	})
	mailSvc, err := mail.New(mail.Options{
		Store: db, Accounts: cfg.MailAccounts, Interval: cfg.MailSweep,
		LLM: llmClient, Model: cfg.ModelBulk, Approvals: approvalSvc, Calendar: calSvc, Telegram: tg,
		OwnerName: cfg.TamerName, Location: cfg.Location, Logger: logger.Logger, OnChange: invalidate,
	})
	if err != nil {
		return fmt.Errorf("build mail: %w", err)
	}
	toolList = slices.Concat(toolList, mailSvc.Tools())
	sources = append(sources, agent.Source{Name: "Mail", Source: mailSvc})
	api = append(api, mailSvc.Routes)

	// Money: read-only bank data through Plaid, synced hourly by a routine.
	moneySvc, err := money.New(money.Options{
		Store: db, ClientID: cfg.PlaidClientID, Secret: cfg.PlaidSecret.Reveal(), Env: cfg.PlaidEnv,
		RedirectURI: cfg.PlaidRedirectURI, Location: cfg.Location, Events: hub, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build money: %w", err)
	}
	toolList = slices.Concat(toolList, moneySvc.Tools())
	api = append(api, moneySvc.Routes)

	// Changes she proposes to Hekate itself; the owner approves them and builds
	// them with Claude Code.
	changeSvc, err := changes.New(changes.Options{Store: db, Approvals: approvalSvc, Location: cfg.Location, Events: hub, Push: notifier, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build changes: %w", err)
	}
	toolList = slices.Concat(toolList, changeSvc.Tools())
	sources = append(sources, agent.Source{Name: "Your change requests", Source: changeSvc})
	api = append(api, changeSvc.Routes)

	// Scheduled routines, and what she can see of herself.
	runner, err := jobs.New(jobs.Options{Store: db, Logger: logger.Logger})
	if err != nil {
		return fmt.Errorf("build routines: %w", err)
	}

	// Her lab: a VM on the homelab she runs commands on, checked nightly for security.
	labSvc, err := lab.New(lab.Options{
		Store: db, Approvals: approvalSvc, Host: cfg.LabHost, Name: cfg.LabName, Dir: cfg.LabDir, CacheDir: cfg.DataDir,
		Location: cfg.Location, Events: hub, Push: notifier, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build lab: %w", err)
	}
	labSource := agent.Source{Name: "Your lab", Source: labSvc}
	if labSvc.Configured() {
		toolList = slices.Concat(toolList, labSvc.Tools())
		sources = append(sources, labSource)
	}
	runner.Add(labSvc.Job())

	// Threads: conversations of their own for longer work, in writing, with work
	// tools (web, the lab) and what she knows about the owner.
	threadTools := slices.Concat(webSvc.Tools(), tg.Tools())
	threadContext := []agent.Source{{Name: "What you know about {{tamer}}", Source: memSvc}}
	labName := ""
	// A second model reviews her lab work in threads, once the lab has its reviewer account.
	var reviewer *review.Reviewer
	// Files passed in threads go through the lab.
	var threadLab threads.Lab
	if labSvc.Configured() {
		threadLab = labSvc
		threadTools = slices.Concat(threadTools, labSvc.ThreadTools())
		threadContext = append(threadContext, labSource)
		labName = cfg.LabName
		reviewer, err = review.New(review.Options{Store: db, LLM: llmClient, Model: cfg.ModelReview, Lab: labSvc,
			LabName: cfg.LabName, Logger: logger.Logger})
		if err != nil {
			return fmt.Errorf("build review: %w", err)
		}
		logger.Info("lab reviews", "ready", reviewer.Ready(), "model", cfg.ModelReview.String())
	}
	threadSvc, err := threads.New(threads.Options{
		Store: db, LLM: llmClient, Deep: cfg.ModelDeep, Chat: cfg.ModelChat, Tools: threadTools, Context: threadContext,
		System: threads.SystemPrompt(labName, reviewer.Ready), Hub: hub, Events: hub, Push: notifier, Reviewer: reviewer, Tamer: cfg.TamerName,
		Lab: threadLab, Vision: cfg.ModelVision, Location: cfg.Location, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build threads: %w", err)
	}
	toolList = slices.Concat(toolList, threadSvc.Tools())
	sources = append(sources, agent.Source{Name: "Your threads", Source: threadSvc})
	api = append(api, threadSvc.Routes)
	selfSvc, err := inspect.New(inspect.Options{
		Store: db, Jobs: runner, Ring: logger.Ring, DeployLog: cfg.DeployLog,
		Checks:  healthChecks(llmClient, synth != nil, stt, calSvc, mailSvc, moneySvc, pushSvc, tg, webSvc, labSvc),
		Version: buildinfo.Version + " (" + buildinfo.Commit + ")", Location: cfg.Location, Events: hub, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build self-inspection: %w", err)
	}
	toolList = slices.Concat(toolList, selfSvc.Tools())
	api = append(api, selfSvc.Routes)

	// Nightly reflection: tidies her memories and writes her diary.
	reflectSvc, err := reflection.New(reflection.Options{
		Store: db, Memory: memSvc, LLM: llmClient, Model: cfg.ModelBackground,
		Tamer: cfg.TamerName, Location: cfg.Location, Events: hub, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build reflection: %w", err)
	}
	runner.Add(reflectSvc.Job())
	runner.Add(moneySvc.Job())
	toolList = slices.Concat(toolList, reflectSvc.Tools())
	sources = append(sources, agent.Source{Name: "Your diary", Source: reflectSvc})
	api = append(api, reflectSvc.Routes)

	// Routines: the heartbeat nudges during waking hours, the morning briefing
	// is gathered when the owner starts their day with her, and the evening
	// check-in asks how the day went.
	routineSvc, err := routines.New(routines.Options{
		Store: db, Jobs: runner, Tasks: taskSvc, Calendar: calSvc, Mail: mailSvc, FollowUps: memSvc,
		Reminders: remSvc, Weather: weatherSvc, Location: cfg.Location, Events: hub, Push: notifier, Logger: logger.Logger,
	})
	if err != nil {
		return fmt.Errorf("build routines: %w", err)
	}
	runner.Add(routineSvc.HeartbeatJobDef())
	runner.Add(routineSvc.CheckInJobDef())
	toolList = slices.Concat(toolList, routineSvc.Tools())
	api = append(api, routineSvc.Routes)

	tools, err := agent.NewRegistry(toolList...)
	if err != nil {
		return fmt.Errorf("register tools: %w", err)
	}
	ag, err := agent.New(agent.Options{
		LLM:       llmClient,
		Store:     db,
		Hub:       hub,
		Synth:     synth,
		Tools:     tools,
		Context:   sources,
		Logger:    logger.Logger,
		Tamer:     cfg.TamerName,
		Location:  cfg.Location,
		Chat:      cfg.ModelChat,
		Deep:      cfg.ModelDeep,
		AssetsDir: cfg.AssetsDir,
		Opener:    routineSvc.Opener,
		CheckIn:   routineSvc.CheckIn,
	})
	if err != nil {
		return fmt.Errorf("build agent: %w", err)
	}
	if err := ag.Start(ctx); err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	if err := threadSvc.Start(ctx); err != nil {
		return fmt.Errorf("start threads: %w", err)
	}

	// The schedulers run until the process is told to stop.
	var background sync.WaitGroup
	background.Go(func() { remSvc.Run(ctx) })
	background.Go(func() { approvalSvc.Run(ctx) })
	background.Go(func() { mailSvc.Run(ctx) })
	background.Go(func() { tg.Run(ctx) })
	background.Go(func() { runner.Run(ctx) })
	background.Go(func() { labSvc.Run(ctx) })

	srv := server.New(server.Options{
		Logger:       logger.Logger,
		DB:           db,
		WebDir:       cfg.WebDir,
		AssetsDir:    cfg.AssetsDir,
		Conversation: ag,
		Threads:      threadSvc,
		Hub:          hub,
		STT:          stt,
		TTS:          synth != nil,
		API:          api,
	})
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No write timeout: WebSocket and streaming responses are long-lived.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	logger.Info("listening", "addr", ln.Addr().String())

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()

	select {
	case err := <-errCh:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	stop() // a second signal now kills the process the default way

	logger.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	hub.Close() // hijacked WebSocket connections are not closed by Shutdown
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := ag.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("agent shutdown: %w", err)
	}
	if err := threadSvc.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("threads shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	background.Wait()
	logger.Info("stopped")
	return nil
}
