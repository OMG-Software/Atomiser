// Command atomiser runs the video-hosting site and its maintenance tasks.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/server"
)

const usage = `Usage: atomiser <command>

  serve       Run the website, with its workers unless disabled (default)
  worker      Run only the transcode and email workers
  migrate     Create or upgrade the database, then exit
  bootstrap   Create the first Configurator
                --email you@example.com --name "Your Name"
                (set ATOMISER_BOOTSTRAP_PASSWORD to choose the password)

Settings come from the environment and .env; see .env.example.
`

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "atomiser:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	command := "serve"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	if command == "help" || command == "-h" || command == "--help" {
		fmt.Print(usage)
		return nil
	}

	commands := map[string]func(context.Context, *config.Config, *sql.DB, []string) error{
		"serve":     serve,
		"worker":    worker,
		"bootstrap": bootstrap,
		"migrate": func(context.Context, *config.Config, *sql.DB, []string) error {
			fmt.Println("Database is up to date.")
			return nil
		},
	}
	action, ok := commands[command]
	if !ok {
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.EnsureDirs(); err != nil {
		return err
	}
	conn, err := db.Open(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := db.Migrate(ctx, conn); err != nil {
		return fmt.Errorf("upgrading the database: %w", err)
	}
	return action(ctx, cfg, conn, args)
}

func serve(ctx context.Context, cfg *config.Config, conn *sql.DB, _ []string) error {
	app, err := server.New(cfg, conn, slog.Default())
	if err != nil {
		return err
	}
	listener, err := listen(cfg)
	if err != nil {
		return err
	}

	// Workers stop only after the HTTP server has drained.
	workerCtx, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWorkers()
	workers := startWorkers(workerCtx, app, cfg.RunTranscodeWorker, cfg.RunEmailWorker)

	srv := &http.Server{Handler: app.Handler, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	slog.Info("listening", "address", listener.Addr().String())

	select {
	case err := <-failed:
		return err
	case err := <-workers:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	stopWorkers()
	return <-workers
}

func worker(ctx context.Context, cfg *config.Config, conn *sql.DB, _ []string) error {
	if !cfg.RunTranscodeWorker && !cfg.RunEmailWorker {
		return errors.New("nothing to run: RUN_TRANSCODE_WORKER and RUN_EMAIL_WORKER are both false")
	}
	app, err := server.New(cfg, conn, slog.Default())
	if err != nil {
		return err
	}
	return <-startWorkers(ctx, app, cfg.RunTranscodeWorker, cfg.RunEmailWorker)
}

// startWorkers runs the selected workers. The channel yields once, when every
// worker has stopped or as soon as one fails.
func startWorkers(ctx context.Context, app *server.App, transcode, email bool) <-chan error {
	done := make(chan error, 1)
	var wg sync.WaitGroup
	start := func(run func(context.Context) error) {
		wg.Go(func() {
			if err := run(ctx); err != nil && ctx.Err() == nil {
				select {
				case done <- err:
				default:
				}
			}
		})
	}
	if transcode {
		start(func(ctx context.Context) error {
			app.Videos.CheckEncoder(ctx)
			return app.Jobs.Run(ctx)
		})
	}
	if email {
		start(app.Notify.Run)
	}
	go func() {
		<-ctx.Done()
		wg.Wait()
		select {
		case done <- nil:
		default:
		}
	}()
	return done
}

// listen opens the unix socket or TCP address to serve on.
func listen(cfg *config.Config) (net.Listener, error) {
	if cfg.ListenSocket == "" {
		return net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	}
	// A socket left behind by a crash would make the bind fail.
	if info, err := os.Lstat(cfg.ListenSocket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("LISTEN_SOCKET %s exists and is not a socket", cfg.ListenSocket)
		}
		if err := os.Remove(cfg.ListenSocket); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", cfg.ListenSocket)
	if err != nil {
		return nil, err
	}
	// nginx runs as a different user and needs to write to the socket.
	if err := os.Chmod(cfg.ListenSocket, 0o666); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func bootstrap(ctx context.Context, _ *config.Config, conn *sql.DB, args []string) error {
	flags := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	email := flags.String("email", "", "email address for the Configurator")
	name := flags.String("name", "", "display name")
	if err := flags.Parse(args); err != nil {
		return err
	}
	address := strings.ToLower(strings.TrimSpace(*email))
	if !strings.Contains(address, "@") || strings.TrimSpace(*name) == "" {
		return errors.New("--email and --name are required")
	}
	password, chosen := os.LookupEnv("ATOMISER_BOOTSTRAP_PASSWORD")
	password = strings.TrimSpace(password)
	if !chosen {
		password = security.GeneratePassword()
	}
	if msg := security.PasswordPolicyError(password); msg != "" {
		return errors.New(msg)
	}
	hash, err := security.HashPassword(ctx, password)
	if err != nil {
		return err
	}
	res, err := conn.ExecContext(ctx, `
		INSERT INTO users (email, password_hash, display_name, role, is_bootstrap)
		SELECT ?, ?, ?, ?, 1 WHERE NOT EXISTS (SELECT 1 FROM users WHERE role = ?)`,
		address, hash, strings.TrimSpace(*name), roles.Configurator, roles.Configurator)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("a Configurator already exists; nothing was changed")
	}
	fmt.Printf("Bootstrap Configurator account created: %s\n", address)
	fmt.Println("This account has full Admin permissions and cannot be demoted or deleted.")
	if !chosen {
		fmt.Printf("One-time password: %s\nChange this password immediately after first login.\n", password)
	}
	return nil
}
