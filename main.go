package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/itzg/go-flagsfiller"
	"github.com/itzg/zapconfigs"
	"go.uber.org/zap"
)

type Args struct {
	Debug                          bool          `usage:"Enable debug logging"`
	Bootstrap                      string        `usage:"Specifies a file with commands to initially send to the server"`
	StopCommand                    string        `default:"stop" usage:"Which command to send to the server to stop it"`
	StopDuration                   time.Duration `usage:"Amount of time in Golang duration to wait after sending the 'stop' command."`
	StopServerAnnounceDelay        time.Duration `default:"0s" usage:"Amount of time in Golang duration to wait after announcing server shutdown"`
	StopServerDelayCommand         string        `use:"Specifies the command to run before StopServerAnnounceDelay runs out. If unset, announces seconds till shutdown" default:""`
	StopServerSkipDelayWhenEmpty   bool          `usage:"Bypass StopServerAnnounceDelay when the server status reports that no players are online"`
	ServerHost                     string        `default:"localhost" usage:"Host of the Minecraft server to query for its status"`
	ServerPort                     int           `default:"25565" usage:"Port of the Minecraft server to query for its status"`
	DetachStdin                    bool          `usage:"Don't forward stdin and allow process to be put in background"`
	RemoteConsole                  bool          `usage:"Allow remote shell connections over SSH to server console"`
	RemoteConsoleBindAddress       string        `default:":2222" usage:"Address to use for the remote shell connection over SSH to server console"`
	Shell                          string        `usage:"When set, pass the arguments to this shell"`
	NamedPipe                      string        `usage:"Optional path to create and read a named pipe for console input"`
	WebsocketConsole               bool          `usage:"Allow remote shell over websocket" env:"WEBSOCKET_CONSOLE"`
	WebsocketAddress               string        `default:"0.0.0.0:80" usage:"Bind address for websocket server" env:"WEBSOCKET_ADDRESS"`
	WebsocketDisableOriginCheck    bool          `default:"false" usage:"Disable checking if origin is trusted" env:"WEBSOCKET_DISABLE_ORIGIN_CHECK"`
	WebsocketAllowedOrigins        []string      `default:"" usage:"Comma-separated list of trusted origins" env:"WEBSOCKET_ALLOWED_ORIGINS"`
	WebsocketPassword              string        `default:"" usage:"Password will be the same as RCON_PASSWORD if unset" env:"WEBSOCKET_PASSWORD"`
	WebsocketDisableAuthentication bool          `default:"false" usage:"Disable websocket authentication" env:"WEBSOCKET_DISABLE_AUTHENTICATION"`
	WebsocketLogBufferSize         int           `default:"50" usage:"Number of log lines to save and send to connecting clients" env:"WEBSOCKET_LOG_BUFFER_SIZE"`
	WebhookURL                     string        `usage:"When set, the server starting, stopped, and failed events are sent to this URL as a JSON POST"`
	WebhookServerInfo              []string      `usage:"Comma-separated list of environment variable names to include with their values as server info in webhook events"`
}

func main() {
	// docker stop sends a SIGTERM, so intercept that and send a 'stop' command to the server
	termChan := make(chan os.Signal, 1)
	signal.Notify(termChan, syscall.SIGTERM)

	// Additionally intercept SIGUSR1 which bypasses StopServerAnnounceDelay (in cases where SIGTERM has **and** hasn't been sent)
	usr1Chan := make(chan os.Signal, 1)
	signal.Notify(usr1Chan, syscall.SIGUSR1)

	var args Args
	err := flagsfiller.Parse(&args)
	if err != nil {
		log.Fatal(err)
	}

	var logger *zap.Logger
	if args.Debug {
		logger = zapconfigs.NewDebugLogger()
	} else {
		logger = zapconfigs.NewDefaultLogger()
	}
	//goland:noinspection GoUnhandledErrorResult
	defer logger.Sync()
	logger = logger.Named("mc-server-runner")

	var cmd *exec.Cmd

	if flag.NArg() < 1 {
		logger.Fatal("Missing executable arguments")
	}

	if args.Shell != "" {
		cmd = exec.Command(args.Shell, flag.Args()...)
	} else {
		cmd = exec.Command(flag.Arg(0), flag.Args()[1:]...)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		logger.Error("Unable to get stdin", zap.Error(err))
	}

	ctx, cancel := context.WithCancel(context.Background())
	errorChan := make(chan error, 1)
	var backgroundFinished sync.WaitGroup

	type writers []io.Writer
	var stdoutWritersList writers
	var stderrWritersList writers
	stdoutWritersList = append(stdoutWritersList, os.Stdout)
	stderrWritersList = append(stderrWritersList, os.Stderr)

	if args.WebsocketConsole {
		wsOutWriter := &wsWriter{
			writerType: "stdout",
		}
		wsErrWriter := &wsWriter{
			writerType: "stderr",
		}

		stdoutWritersList = append(stdoutWritersList, wsOutWriter)
		stderrWritersList = append(stderrWritersList, wsErrWriter)

		backgroundFinished.Add(1)
		go runWebsocketServer(
			ctx,
			logger,
			errorChan,
			&backgroundFinished,
			wsOutWriter,
			wsErrWriter,
			stdin,
			args.WebsocketDisableAuthentication,
			args.WebsocketAddress,
			args.WebsocketAllowedOrigins,
			args.WebsocketDisableOriginCheck,
			args.WebsocketLogBufferSize,
			args.WebsocketPassword,
		)
	}

	if args.RemoteConsole {
		sshStdoutPipe := newPipeWriter(logger)
		sshStderrPipe := newPipeWriter(logger)

		stdoutWritersList = append(stdoutWritersList, sshStdoutPipe)
		stderrWritersList = append(stderrWritersList, sshStderrPipe)

		// Create readers for the console
		sshStdoutReader := sshStdoutPipe.AddReader()
		sshStderrReader := sshStderrPipe.AddReader()

		console := makeConsole(stdin, sshStdoutReader, sshStderrReader)

		// Relay stdin between outside and server
		if !args.DetachStdin {
			go consoleInRoutine(os.Stdin, console, logger)
		}

		go consoleOutRoutine(os.Stdout, console, stdOutTarget, logger)
		go consoleOutRoutine(os.Stderr, console, stdErrTarget, logger)

		go runRemoteShellServer(console, logger, args.RemoteConsoleBindAddress)

		logger.Info("Running with remote console support")
	}

	if len(stdoutWritersList) == 1 {
		logger.Debug("Directly assigning stdout/stderr")
		cmd.Stdout = stdoutWritersList[0]
		cmd.Stderr = stderrWritersList[0]
	} else {
		logger.Debug("Assigning MultiWriter for for stdout/stderr")
		cmd.Stdout = io.MultiWriter(stdoutWritersList...)
		cmd.Stderr = io.MultiWriter(stderrWritersList...)
	}

	if !args.RemoteConsole {
		if hasRconCli() && args.NamedPipe == "" && !args.WebsocketConsole {
			logger.Debug("Directly assigning stdin")
			cmd.Stdin = os.Stdin
			stdin = os.Stdin
		} else {
			go relayStdin(logger, stdin)
		}
	}

	webhook := newWebhookNotifier(logger, args.WebhookURL, args.WebhookServerInfo, webhookTimeout)

	err = cmd.Start()
	if err != nil {
		logger.Error("Failed to start", zap.Error(err))
	} else {
		webhook.Starting()
	}

	if args.Bootstrap != "" {
		bootstrapContent, err := os.ReadFile(args.Bootstrap)
		if err != nil {
			logger.Error("Failed to read bootstrap commands", zap.Error(err))
		}
		_, err = stdin.Write(bootstrapContent)
		if err != nil {
			logger.Error("Failed to write bootstrap content", zap.Error(err))
		}
	}

	if args.NamedPipe != "" {
		err2 := handleNamedPipe(ctx, args.NamedPipe, stdin, errorChan)
		if err2 != nil {
			logger.Fatal("Failed to setup named pipe", zap.Error(err2))
		}
	}

	cmdExitChan := make(chan int, 1)

	go func() {
		waitErr := cmd.Wait()
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode := exitErr.ExitCode()
				logger.Warn("Minecraft server failed. Inspect logs above for errors that indicate cause. DO NOT report this line as an error.",
					zap.Int("exitCode", exitCode))
				if exitCode == 137 {
					logger.Error("Exit code 137 usually indicates the process was killed due to excessive memory use.")
					logSystemMemory(logger)
				}
				cmdExitChan <- exitCode
			}
			return
		} else {
			cmdExitChan <- 0
		}
	}()

	onlinePlayers := func() (int, error) {
		return queryOnlinePlayers(args.ServerHost, args.ServerPort, playerCountQueryTimeout)
	}

	var timer *time.Timer

	for {
		select {
		case <-termChan:
			logger.Debug("SIGTERM caught")
			logger.Info("gracefully stopping server...")
			cancel()
			if shouldAnnounceStop(logger, args.StopServerAnnounceDelay, args.StopServerSkipDelayWhenEmpty, onlinePlayers) {
				if args.StopServerDelayCommand == "" {
					announceStop(logger, stdin, args.StopServerAnnounceDelay)
				} else {
					runStopDelayCommand(logger, stdin, args.StopServerDelayCommand)
				}

				logger.Info("Sleeping before server stop", zap.Duration("sleepTime", args.StopServerAnnounceDelay))
				timer = time.AfterFunc(args.StopServerAnnounceDelay, func() {
					logger.Info("StopServerAnnounceDelay elapsed, stopping server")
					terminate(logger, stdin, cmd, args.StopDuration, args.StopCommand)
				})
			} else {
				terminate(logger, stdin, cmd, args.StopDuration, args.StopCommand)
			}

		case <-usr1Chan:
			if timer != nil {
				if timer.Stop() {
					logger.Info("SIGUSR1 caught, bypassing running StopServerAnnounceDelay")
					cancel()
					terminate(logger, stdin, cmd, args.StopDuration, args.StopCommand)
				} else {
					logger.Info("SIGUSR1 caught, StopServerAnnounceDelay already elapsed, server is already stopping")
				}
			} else {
				logger.Info("SIGUSR1 caught, gracefully stopping server... (without StopServerAnnounceDelay)")
				cancel()
				terminate(logger, stdin, cmd, args.StopDuration, args.StopCommand)
			}

		case backgroundErr := <-errorChan:
			logger.Error("Error during background processing", zap.Error(backgroundErr))
			cancel()
			terminate(logger, stdin, cmd, args.StopDuration, args.StopCommand)

		case exitCode := <-cmdExitChan:
			cancel()
			webhook.Exited(exitCode)
			logger.Debug("Waiting on background processes to finish")
			backgroundFinished.Wait()
			logger.Info("Done")
			os.Exit(exitCode)
		}
	}

}

func relayStdin(logger *zap.Logger, stdin io.WriteCloser) {
	_, err := io.Copy(stdin, os.Stdin)
	if err != nil {
		logger.Error("Failed to relay standard input", zap.Error(err))
	}
}

func hasRconCli() bool {
	if strings.ToUpper(os.Getenv("ENABLE_RCON")) == "TRUE" {
		_, err := exec.LookPath("rcon-cli")
		return err == nil
	} else {
		return false
	}
}

func sendRconCommand(cmd ...string) error {
	rconConfigFile := os.Getenv("RCON_CONFIG_FILE")
	if rconConfigFile == "" {
		port := os.Getenv("RCON_PORT")
		if port == "" {
			port = "25575"
		}

		password := os.Getenv("RCON_PASSWORD")
		if password == "" {
			password = "minecraft"
		}

		args := []string{"--port", port,
			"--password", password}
		args = append(args, cmd...)

		rconCliCmd := exec.Command("rcon-cli", args...)

		return rconCliCmd.Run()
	} else {

		args := []string{"--config", rconConfigFile}
		args = append(args, cmd...)

		rconCliCmd := exec.Command("rcon-cli", args...)

		return rconCliCmd.Run()
	}
}

// sendCommand will send the given command via RCON when available, otherwise it will write to the given stdin
func sendCommand(stdin io.Writer, cmd ...string) error {
	if hasRconCli() {
		return sendRconCommand(cmd...)
	} else {
		_, err := stdin.Write([]byte(strings.Join(cmd, " ") + "\n"))
		return err
	}
}

// terminate sends `stop` to the server and kill process once stopDuration elapsed
func terminate(logger *zap.Logger, stdin io.Writer, cmd *exec.Cmd, stopDuration time.Duration, stopCommand string) {
	if stopCommand == "" {
		stopCommand = "stop"
	}
	if hasRconCli() {
		err := stopWithRconCli(stopCommand)
		if err != nil {
			logger.Error("Failed to stop using rcon-cli", zap.Error(err))
			stopViaConsole(logger, stdin, stopCommand)
		}
	} else {
		stopViaConsole(logger, stdin, stopCommand)
	}

	logger.Info("Waiting for completion...")
	if stopDuration != 0 {
		time.AfterFunc(stopDuration, func() {
			logger.Error("Took too long, so killing server process")
			err := cmd.Process.Kill()
			if err != nil {
				logger.Error("Failed to forcefully kill process")
			}
		})
	}
}

func runStopDelayCommand(logger *zap.Logger, stdin io.Writer, command string) {
	logger.Info("Sending shutdown command to Minecraft server")

	err := sendCommand(stdin, command)
	if err != nil {
		logger.Error("Failed to send custom command", zap.Error(err))
	}
}

func announceStop(logger *zap.Logger, stdin io.Writer, shutdownDelay time.Duration) {
	logger.Info("Sending shutdown announce 'say' to Minecraft server")

	err := sendCommand(stdin, "say", fmt.Sprintf("Server shutting down in %0.f seconds", shutdownDelay.Seconds()))
	if err != nil {
		logger.Error("Failed to send 'say' command", zap.Error(err))
	}
}

func stopWithRconCli(stopCommand string) error {
	log.Println("Stopping with rcon-cli")

	return sendRconCommand(stopCommand)
}

func stopViaConsole(logger *zap.Logger, stdin io.Writer, stopCommand string) {
	logger.Info("Sending '" + stopCommand + "' to Minecraft server...")
	_, err := stdin.Write([]byte(stopCommand + "\n"))
	if err != nil {
		logger.Error("Failed to write stop command to server console", zap.Error(err))
	}
}
