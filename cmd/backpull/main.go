package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"backpull/internal/config"
	"backpull/internal/job"
	"backpull/internal/localclient"
	"backpull/internal/sshclient"
	"backpull/internal/store"
	"backpull/internal/util"
	logging "backpull/pkg/logger"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to config file")
	only := flag.String("only", "", "comma-separated job names to run (default: all non-manual jobs)")
	dryRun := flag.Bool("dry-run", false, "print what would run without connecting")
	flag.Parse()

	if err := run(*cfgPath, *only, *dryRun); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(cfgPath, only string, dryRun bool) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	jobs, err := util.FilterJobs(cfg.Jobs, only)
	if err != nil {
		return err
	}

	now := time.Now()
	for i := range jobs {
		jobs[i].Output = util.Expand(jobs[i].Output, now)
		jobs[i].OutputDir = util.Expand(jobs[i].OutputDir, now)
	}

	hosts := util.HostsFor(jobs, cfg.Hosts)

	if dryRun {
		out := store.NewRun(cfg.Destination, now)
		where := map[string]string{config.LocalHost: config.LocalHost}
		for _, h := range hosts {
			where[h.Name] = fmt.Sprintf("%s: %s@%s:%d", h.Name, h.User, h.Host, h.Port)
		}
		if len(hosts) > 0 {
			fmt.Printf("dry run: %d job(s), remote ones on %d host(s)\n", len(jobs), len(hosts))
		} else {
			fmt.Printf("dry run: %d job(s), all local\n", len(jobs))
		}
		for _, j := range jobs {
			path := filepath.Join(out.Dir(), j.Name, j.Output)
			if j.OutputDir != "" {
				path = filepath.Join(j.OutputDir, j.Output)
			}
			fmt.Printf("  %s [%s]\n    command: %s\n    output:  %s\n", j.Name, where[j.Host], j.Command, path)
		}
		return nil
	}

	logger, err := logging.InitLogger(cfg.Log.Level)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer func() { _ = logger.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// connect to every host before the first job, so passphrase prompts come
	// at the start
	clients := make(map[string]*sshclient.Client, len(hosts))
	connErrs := make(map[string]error)
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()
	dialer := sshclient.NewDialer(logger)
	for _, h := range hosts {
		if err := ctx.Err(); err != nil {
			return err
		}
		logger.Info("connecting", zap.String("host", h.Name), zap.String("address", h.Host), zap.String("user", h.User), zap.Int("port", h.Port))
		client, err := dialer.Connect(h)
		if err != nil {
			logger.Error("connect failed", zap.String("host", h.Name), zap.Error(err))
			connErrs[h.Name] = err
			continue
		}
		logger.Info("connected", zap.String("host", h.Name))
		clients[h.Name] = client
	}
	local := localclient.New(logger)

	out := store.NewRun(cfg.Destination, now)
	// jobs with output_dir bypass the run dir; logging it then is misleading
	dirField := zap.Skip()
	for _, j := range jobs {
		if j.OutputDir == "" {
			dirField = zap.String("dir", out.Dir())
			break
		}
	}
	logger.Info("starting run", dirField, zap.Int("jobs", len(jobs)))

	type result struct {
		name string
		err  error
	}

	start := time.Now()
	var results []result
	for _, j := range jobs {
		jobLog := logger.With(zap.String("host", j.Host))
		var err error
		client, connected := clients[j.Host]
		switch {
		case j.Host == config.LocalHost:
			err = job.Run(ctx, jobLog, local, out, j)
		case connected:
			err = job.Run(ctx, jobLog, client, out, j)
		default:
			err = fmt.Errorf("host %q is not connected: %w", j.Host, connErrs[j.Host])
		}
		if err != nil {
			jobLog.Error("job failed", zap.String("job", j.Name), zap.Error(err))
		}
		results = append(results, result{name: j.Name, err: err})
		if err != nil && ctx.Err() != nil {
			break
		}
	}

	failed := 0
	for _, r := range results {
		if r.err != nil {
			failed++
			logger.Error("summary: failed", zap.String("job", r.name), zap.Error(r.err))
		} else {
			logger.Info("summary: ok", zap.String("job", r.name))
		}
	}

	logger.Info("run complete",
		zap.Int("jobs", len(results)),
		zap.Int("failed", failed),
		dirField,
		zap.Duration("duration", time.Since(start).Round(time.Millisecond)),
	)
	if failed > 0 {
		return fmt.Errorf("%d of %d jobs failed", failed, len(results))
	}
	return nil
}
