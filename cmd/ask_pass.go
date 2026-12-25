package main

// Taken from https://github.com/argoproj/argo-cd/blob/ae19965ff75fd6ba199914b258d751d6b7ea876c/cmd/argocd-git-ask-pass/commands/argocd_git_ask_pass.go
// All courtesy to the original authors.

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	"github.com/argoproj/argo-cd/v3/util/askpass"
	"github.com/argoproj/argo-cd/v3/util/errors"
	grpc_util "github.com/argoproj/argo-cd/v3/util/grpc"
	"github.com/argoproj/argo-cd/v3/util/io"
)

const (
	// cliName is the name of the CLI
	cliName = "argocd-git-ask-pass"

	askPassHealthCheckTimeout = 2 * time.Second
)

// getAskPassSocketPath returns the Unix domain socket path for the askpass
// server, honoring ARGOCD_ASK_PASS_SOCK when set and falling back to
// askpass.SocketPath.
func getAskPassSocketPath() string {
	if p := os.Getenv(askpass.AKSPASS_SOCKET_PATH_ENV); p != "" {
		return p
	}
	return askpass.SocketPath
}

// askPassHealthzCheck returns a controller-runtime healthz.Checker that verifies
// the askpass Unix domain socket is actively accepting connections. If the
// background askpass gRPC server exits unexpectedly, subsequent git operations
// fail permanently with "connect: connection refused" unless the liveness probe
// detects the dead socket and lets Kubernetes restart the pod.
func askPassHealthzCheck(socketPath string) healthz.Checker {
	return func(_ *http.Request) error {
		conn, err := net.DialTimeout("unix", socketPath, askPassHealthCheckTimeout)
		if err != nil {
			return fmt.Errorf("askpass socket %q is unreachable: %w", socketPath, err)
		}
		_ = conn.Close()
		return nil
	}
}

func NewAskPassCommand() *cobra.Command {
	var command = cobra.Command{
		Use:               cliName,
		Short:             "Argo CD git credential helper",
		DisableAutoGenTag: true,
		Run: func(c *cobra.Command, args []string) {
			ctx := c.Context()

			if len(os.Args) != 2 {
				errors.CheckError(fmt.Errorf("expected 1 argument, got %d", len(os.Args)-1))
			}
			nonce := os.Getenv(askpass.ASKPASS_NONCE_ENV)
			if nonce == "" {
				errors.CheckError(fmt.Errorf("%s is not set", askpass.ASKPASS_NONCE_ENV))
			}
			conn, err := grpc_util.BlockingNewClient(ctx, "unix", getAskPassSocketPath(), nil, grpc.WithTransportCredentials(insecure.NewCredentials()))
			errors.CheckError(err)
			defer io.Close(conn)
			client := askpass.NewAskPassServiceClient(conn)

			creds, err := client.GetCredentials(ctx, &askpass.CredentialsRequest{Nonce: nonce})
			errors.CheckError(err)
			switch {
			case strings.HasPrefix(os.Args[1], "Username"):
				fmt.Println(creds.Username)
			case strings.HasPrefix(os.Args[1], "Password"):
				fmt.Println(creds.Password)
			default:
				errors.CheckError(fmt.Errorf("unknown credential type '%s'", os.Args[1]))
			}
		},
	}

	return &command
}
