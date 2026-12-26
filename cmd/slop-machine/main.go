package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/TKrisee/slop-machine/internal/credential"
	"github.com/TKrisee/slop-machine/internal/debug"
	"github.com/TKrisee/slop-machine/internal/launch"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/server"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/update"
	"github.com/TKrisee/slop-machine/internal/workspace"
	"github.com/TKrisee/slop-machine/seed"
	"github.com/TKrisee/slop-machine/web"
)

func main() {
	dataDirectory := flag.String("data-dir", "", "data directory (default: user configuration directory/SlopMachine)")
	noBrowser := flag.Bool("no-browser", false, "at start, print the one-use launch URL instead of opening a browser")
	enableAgentRuns := flag.Bool("enable-agent-runs", fullApp, "run agents on project requests in this app data directory")
	loginLaunch := flag.Bool("login-launch", false, "resume saved projects without opening a browser at login")

	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runWithOptions(ctx, *dataDirectory, *noBrowser, *enableAgentRuns, *loginLaunch, credential.NewSystem()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runWithOptions(ctx context.Context, dataDirectory string, noBrowser, enableAgentRuns, loginLaunch bool, credentials credential.Backend) error {
	ctx, quit := context.WithCancel(ctx)
	defer quit()
	if dataDirectory == "" {
		configDirectory, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("locate data directory: %w", err)
		}
		dataDirectory = filepath.Join(configDirectory, "SlopMachine")
	}
	dataDirectory, err := privateDataDirectory(dataDirectory)
	if err != nil {
		return err
	}
	if loginLaunch {
		if err := platform.UseLoginPath(dataDirectory); err != nil {
			slog.Warn("started at login without the last start's PATH", "error", err)
		}
	}
	lock, err := lockDirectory(dataDirectory)
	if errors.Is(err, errInstanceRunning) {
		if loginLaunch {
			return nil
		}
		if noBrowser {
			fmt.Println("Slop Machine is already running. Start it without --no-browser to open it in your browser.")
			return nil
		}
		quits, err := requestOpen(ctx, dataDirectory, build())
		if err != nil {
			return fmt.Errorf("Slop Machine is already running but could not open your browser: %w", err)
		}
		if !quits {
			return nil
		}
		fmt.Println("Another version of Slop Machine is running. This one starts when that one has quit.")
		if lock, err = waitForLock(ctx, dataDirectory); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	defer lock.Close()
	if err := debug.Open(dataDirectory); err != nil {
		return fmt.Errorf("open the debug log: %w", err)
	}
	database, err := store.Open(filepath.Join(dataDirectory, "agentchat.sqlite3"), credential.New(credentials, dataDirectory))
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer database.Close()

	prefs, err := database.Settings(ctx)
	if err != nil {
		return err
	}
	listener, err := listenPreview(prefs.Port)
	if err != nil {
		return fmt.Errorf("listen on localhost: %w", err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	updates := update.New(server.Version, func(checkCtx context.Context) bool {
		settings, err := database.Settings(checkCtx)
		return err == nil && settings.CheckUpdates
	})
	oauth := server.NewMCPOAuth(database, "http://"+address)
	defer oauth.Close()
	proxy := mcpproxy.New(mcpproxy.Config{HTTPClient: oauth.HTTPClient})
	defer proxy.Close()
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve app executable: %w", err)
	}
	platformRuntime := platform.New(platform.Config{Executable: executable, DataDirectory: dataDirectory, ManageLogin: fullApp, AgentRuns: enableAgentRuns})
	defer platformRuntime.Close()
	platformRuntime.KeepAwake(prefs.KeepAwake)
	// The saved choice applies at every start, so a default-on login entry
	// exists and keeps this start's PATH.
	if err := platformRuntime.SetLoginPreference(prefs.StartOnLogin); err != nil {
		slog.Warn("could not apply start on login", "error", err)
	}
	serviceContext, cancelService := context.WithCancel(ctx)
	defer cancelService()
	projectLauncher := launch.New()
	defer projectLauncher.Close()
	builtIn, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		return err
	}
	library, err := skills.Open(dataDirectory, builtIn)
	if err != nil {
		return fmt.Errorf("open the skill library: %w", err)
	}
	providers := &providerRuntime{database: database, data: dataDirectory}
	providers.measureStorage(serviceContext)
	config := server.Config{
		Store: database, Host: address, Assets: web.Assets(), Logger: slog.Default(), StartPort: prefs.Port,
		Updates: updates, Launches: projectLauncher, MCPOAuth: oauth, MCPProxy: proxy, Skills: library, OpenFolder: openOnScreen,
		UsageView:   providers.usageView,
		RuntimeView: providers.view,
		SettingsChanged: func(_ context.Context, patch store.SettingsPatch, settings store.Settings) error {
			if patch.KeepAwake != nil {
				platformRuntime.KeepAwake(settings.KeepAwake)
			}
			if patch.StartOnLogin != nil {
				return platformRuntime.SetLoginPreference(settings.StartOnLogin)
			}
			return nil
		},
	}
	var agentDone chan error
	if enableAgentRuns {
		binding := mcpBinding{proxy: proxy, url: "http://" + address + server.MCPProxyPath, pulls: oauth.GitHubPullRequests()}
		agents, err := openAgentRuns(serviceContext, providers, platformRuntime, library, binding)
		if err != nil {
			if serviceContext.Err() != nil {
				return serviceContext.Err()
			}
			config.AgentProblem = reportAgentStartupProblem(serviceContext, database, err)
		} else {
			config.SubmitProjectInput = agents.engine.Submit
			config.Reacted = agents.engine.Reacted
			config.RulesChanged = agents.engine.RulesChanged
			config.RemoveProject = agents.engine.RemoveProject
			config.UpdateFolder = agents.engine.UpdateFolder
			config.FolderBehind = agents.engine.FolderBehind
			config.InspectFolder = func(inspectCtx context.Context, path string) (string, string, error) {
				repo, err := agents.workspaces.InspectExisting(inspectCtx, path)
				return repo.Folder, repo.CommonDir, err
			}
			runtimeDone := make(chan struct{})
			go func() { defer close(runtimeDone); providers.monitor(serviceContext) }()

			done := make(chan error, 1)
			agentDone = done
			go func() { done <- agents.engine.Run(serviceContext); close(done) }()
			defer func() {
				cancelService()
				<-done
				<-runtimeDone
				_ = agents.router.Close()
			}()
		}
	}
	handler := server.New(config)
	localLauncher, err := listenLauncher(dataDirectory)
	if err != nil {
		return fmt.Errorf("listen for local relaunches: %w", err)
	}
	launcherDone := make(chan struct{})
	go func() {
		defer close(launcherDone)
		serveLauncher(localLauncher, dataDirectory, build(), func() error {
			url, err := handler.LaunchURL()
			if err != nil {
				return err
			}
			return openOnScreen(serviceContext, url)
		}, quit)
	}()
	defer func() {
		_ = localLauncher.Close()
		<-launcherDone
	}()
	httpServer := &http.Server{
		Handler: debug.Requests(handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		IdleTimeout: 60 * time.Second,
		BaseContext: func(net.Listener) context.Context { return serviceContext },
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpServer.Serve(listener) }()
	go updates.Run(serviceContext)

	if !loginLaunch {
		url, err := handler.LaunchURL()
		if err != nil {
			_ = httpServer.Close()
			return fmt.Errorf("create launch URL: %w", err)
		}
		if noBrowser {
			fmt.Println(url)
		} else if err := openOnScreen(ctx, url); err != nil {
			fmt.Fprintln(os.Stderr, "Could not open a browser. Open this one-use launch URL:")
			fmt.Println(url)
		}
	}

	var agentError error
	select {
	case err := <-serveDone:
		return err
	case agentError = <-agentDone:
	case <-ctx.Done():
	}
	cancelService()
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := httpServer.Shutdown(shutdown); err != nil {
		_ = httpServer.Close()
		return fmt.Errorf("shut down HTTP server: %w", err)
	}
	if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if agentError != nil && !errors.Is(agentError, context.Canceled) {
		return fmt.Errorf("project engine stopped: %w", agentError)
	}
	return nil
}

// reportAgentStartupProblem tells the operator that agent work is paused and
// returns the notice the app shows.
func reportAgentStartupProblem(ctx context.Context, database *store.Store, startupErr error) string {
	const title = "Agent providers could not start"
	message := "Agent work is paused. Check the provider installation and check sandbox, then restart Slop Machine. Chat messages are still saved."
	if errors.Is(startupErr, workspace.ErrGit) {
		message = startupErr.Error()
	}
	slog.Warn("agent work is paused", "error", startupErr)
	if _, err := database.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: store.ShopID, ClientID: "agent-startup-unavailable",
		Title: title, Text: message, Detail: startupErr.Error(), MentionOperator: true,
	}); err != nil {
		slog.Error("could not save agent startup notice", "error", err)
	}
	return message
}

func listenPreview(port int) (net.Listener, error) {
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return net.Listen("tcp4", "127.0.0.1:0")
	}
	return listener, nil
}

const openTimeout = 5 * time.Second

// openOnScreen opens an address in the browser, or a folder.
func openOnScreen(ctx context.Context, target string) error {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	return platform.OpenWithSystem(ctx, target)
}

var errInstanceRunning = errors.New("Slop Machine is already running for this data directory")

// waitForLock waits for the running app to quit: its agents' programs end first.
func waitForLock(ctx context.Context, directory string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		lock, err := lockDirectory(directory)
		if !errors.Is(err, errInstanceRunning) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w and did not quit", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func lockDirectory(directory string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(directory, ".instance.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	if err := platform.LockFile(file); err != nil {
		_ = file.Close()
		if errors.Is(err, platform.ErrLocked) {
			return nil, errInstanceRunning
		}
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	return file, nil
}
