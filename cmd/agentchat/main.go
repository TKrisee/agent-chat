package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/TKrisee/agent-chat/internal/credential"
	"github.com/TKrisee/agent-chat/internal/launch"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/platform"
	"github.com/TKrisee/agent-chat/internal/server"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/update"
	"github.com/TKrisee/agent-chat/web"
)

func main() {
	dataDirectory := flag.String("data-dir", "", "data directory (default: user configuration directory/AgentChat)")
	noBrowser := flag.Bool("no-browser", false, "print the one-use launch URL instead of opening a browser")
	enableAgentRuns := flag.Bool("enable-agent-runs", defaultAgentRuns, "run agents on project requests in this app data directory")
	manageLogin := flag.Bool("manage-login-item", false, "allow explicit Settings changes to manage this installed app's login item")
	loginLaunch := flag.Bool("login-launch", false, "resume saved projects without opening a browser at login")

	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runWithOptions(ctx, *dataDirectory, *noBrowser, *enableAgentRuns, *manageLogin, *loginLaunch, credential.NewSystem()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dataDirectory string, noBrowser, enableAgentRuns bool) error {
	return runWithOptions(ctx, dataDirectory, noBrowser, enableAgentRuns, false, false, nil)
}

func runWithOptions(ctx context.Context, dataDirectory string, noBrowser, enableAgentRuns, manageLogin, loginLaunch bool, credentials credential.System) error {
	if dataDirectory == "" {
		configDirectory, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("locate data directory: %w", err)
		}
		dataDirectory = filepath.Join(configDirectory, "AgentChat")
	}
	dataDirectory, err := privateDataDirectory(dataDirectory)
	if err != nil {
		return err
	}
	lock, err := lockDirectory(dataDirectory)
	if errors.Is(err, errInstanceRunning) {
		if loginLaunch {
			return nil
		}
		url, err := requestLaunchURL(ctx, dataDirectory)
		if err != nil {
			return fmt.Errorf("Agent Chat is already running but could not provide a launch URL: %w", err)
		}
		openBrowser(ctx, url, noBrowser)
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()

	if credentials != nil && (noBrowser || loginLaunch) {
		credentials.EndStartup()
	}
	database, err := store.OpenWithVault(filepath.Join(dataDirectory, "agentchat.sqlite3"), credential.New(credentials, dataDirectory))
	if credentials != nil && !noBrowser && !loginLaunch {
		credentials.EndStartup()
	}
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer database.Close()

	prefs, err := database.Settings(ctx, store.OperatorID)
	if err != nil {
		return err
	}
	listener, err := listenPreview(prefs.Port)
	if err != nil {
		return fmt.Errorf("listen on localhost: %w", err)
	}
	defer listener.Close()
	handler, err := server.New(database, listener.Addr().String(), web.Assets(), slog.Default())
	if err != nil {
		return fmt.Errorf("create local session: %w", err)
	}
	handler.SetStartPort(prefs.Port)
	updates := update.New(server.Version, func(checkCtx context.Context) bool {
		settings, err := database.Settings(checkCtx, store.OperatorID)
		return err == nil && settings.CheckUpdates
	})
	handler.SetUpdateChecker(updates)
	oauth := server.NewMCPOAuth(database, "http://"+listener.Addr().String())
	handler.SetMCPOAuth(oauth)
	proxy := mcpproxy.New(mcpproxy.Config{HTTPClient: oauth.HTTPClient})
	defer proxy.Close()
	proxyURL := handler.SetMCPProxy(proxy)
	executable, err := os.Executable()
	if err != nil && manageLogin {
		return fmt.Errorf("resolve app executable: %w", err)
	}
	platformRuntime := platform.New(platform.Config{Executable: executable, DataDirectory: dataDirectory, ManageLogin: manageLogin})
	defer platformRuntime.Close()
	platformRuntime.KeepAwake(prefs.KeepAwake)
	platformRuntime.InspectLogin(ctx)
	serviceContext, cancelService := context.WithCancel(ctx)
	defer cancelService()
	projectLauncher := launch.New()
	defer projectLauncher.Close()
	handler.SetLaunchController(projectLauncher)
	library, err := openSkillLibrary(serviceContext, dataDirectory, database, handler)
	if err != nil {
		if serviceContext.Err() != nil {
			return serviceContext.Err()
		}
		slog.Warn("skill library unavailable", "error", err)
	}

	handler.SetSettingsChanged(func(changeCtx context.Context, patch store.SettingsPatch, settings store.Settings) error {
		if patch.KeepAwake != nil {
			platformRuntime.KeepAwake(settings.KeepAwake)
		}
		if patch.StartOnLogin != nil {
			platformRuntime.SetLoginPreference(changeCtx, settings.StartOnLogin)
		}
		return nil
	})
	var providers *providerRuntime
	storageOnly := &providerRuntime{database: database, data: dataDirectory}
	storageOnly.measureStorage(serviceContext)
	handler.SetRuntimeView(func(viewCtx context.Context) store.RuntimeView {
		var view store.RuntimeView
		if providers != nil {
			view = providers.view(viewCtx)
		} else {
			settings, _ := database.Settings(viewCtx, store.OperatorID)
			storageOnly.mu.RLock()
			storage := storageOnly.storage
			storageOnly.mu.RUnlock()
			view.Storage = storageAtVolume(storage, dataDirectory, settings.FreeFloorGB)
		}
		state := platformRuntime.Status()
		notes := []string{}
		if state.LoginNote != "" {
			notes = append(notes, state.LoginNote)
		}
		if state.KeepAwakeNote != "" {
			notes = append(notes, state.KeepAwakeNote)
		}
		view.App = &store.AppRuntimeStatus{Login: state.LoginState, Awake: state.KeepAwakeState, Note: strings.Join(notes, " ")}
		return view
	})
	var agentDone chan error
	if enableAgentRuns {
		agents, err := openAgentRuns(serviceContext, dataDirectory, database, platformRuntime, library, mcpBinding{proxy: proxy, url: proxyURL})
		if agents != nil && agents.runtime != nil {
			providers = agents.runtime
		}
		if err != nil {
			if serviceContext.Err() != nil {
				return serviceContext.Err()
			}
			reportAgentStartupProblem(serviceContext, handler, database, err)
		} else {
			handler.EnableProjectInputs(agents.engine.Submit)
			handler.SetFolderInspector(func(inspectCtx context.Context, path string) (string, string, error) {
				repo, err := agents.workspaces.InspectExisting(inspectCtx, path)
				return repo.Folder, repo.CommonDir, err
			})
			runtimeDone := make(chan struct{})
			go func() { defer close(runtimeDone); agents.runtime.monitor(serviceContext) }()

			done := make(chan error, 1)
			agentDone = done
			go func() { done <- agents.engine.Run(serviceContext); close(done) }()
			defer func() {
				cancelService()
				<-done
				<-runtimeDone
				_ = agents.providerResources.Close()
			}()
		}
	}
	localLauncher, err := listenLauncher(dataDirectory)
	if err != nil {
		return fmt.Errorf("listen for local relaunches: %w", err)
	}
	launcherDone := make(chan struct{})
	go func() {
		defer close(launcherDone)
		serveLauncher(localLauncher, handler.LaunchURL)
	}()
	defer func() {
		_ = localLauncher.Close()
		<-launcherDone
	}()
	httpServer := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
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
		openBrowser(ctx, url, noBrowser)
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

func reportAgentStartupProblem(ctx context.Context, handler *server.Server, database *store.Store, startupErr error) {
	const title = "Agent providers could not start"
	const message = "Agent work is paused. Check the provider installation and check sandbox, then restart Agent Chat. Chat messages are still saved."
	handler.SetAgentStartupProblem(message)
	slog.Warn("agent work is paused", "error", startupErr)
	if _, err := database.SendAppMessage(ctx, store.OperatorID, store.AppMessageInput{
		ChannelID: store.ShopID, RequesterID: store.OperatorID, ClientID: "agent-startup-unavailable",
		Title: title, Text: message, MentionOperator: true,
	}); err != nil {
		slog.Error("could not save agent startup notice", "error", err)
	}
}

func listenPreview(port int) (net.Listener, error) {
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if errors.Is(err, syscall.EADDRINUSE) {
		return net.Listen("tcp4", "127.0.0.1:0")
	}
	return listener, err
}

func openBrowser(ctx context.Context, url string, noBrowser bool) {
	if !noBrowser {
		openContext, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := exec.CommandContext(openContext, "/usr/bin/open", url).Run(); err == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "Could not open a browser. Open this one-use launch URL:")
	}
	fmt.Println(url)
}

var errInstanceRunning = errors.New("Agent Chat is already running for this data directory")

func lockDirectory(directory string) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(directory, ".instance.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errInstanceRunning
		}
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	return file, nil
}
