package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Neon-Dolls/neondoll-shellbody/internal/body"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/enrollment"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/execution/process"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/interaction"
	"github.com/Neon-Dolls/neondoll-shellbody/internal/localchat"
)

// The daemon and the combined flagged CLI share the authenticated frame
// stream, executor and capability advertisement from #25.
func combinedDialer(wsURL string, creds body.Credentials) func(context.Context) (interaction.Session, string, error) {
	adapter := execution.NewCore5(process.NewExecutor(), 30*time.Second)
	return func(ctx context.Context) (interaction.Session, string, error) {
		fs, id, err := body.DialCore5Frames(ctx, wsURL, body.Core5Credentials(creds), adapter)
		if err != nil {
			return interaction.Session{}, "", err
		}
		return interaction.Session{Write: fs.Write, Read: fs.Read, Close: fs.Close, Done: fs.Done(), IdleFrames: fs.IdleFrames()}, id, nil
	}
}

func attachLocalChat() error {
	path, err := localchat.SocketPath()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return localchat.Attach(ctx, path, os.Stdin, os.Stdout)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("neondoll-shellbody daemon", flag.ContinueOnError)
	stateDir := fs.String("state-dir", ".neondoll-shellbody", "directory containing the enrolled Body state")
	wsURL := fs.String("core-url", "", "Core WebSocket URL (wss:// required except for loopback)")
	doll := fs.String("doll", "default", "Doll to address in chat")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected daemon argument %q", fs.Arg(0))
	}
	endpoint, err := url.Parse(*wsURL)
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "ws" && endpoint.Scheme != "wss") || endpoint.User != nil || endpoint.Fragment != "" {
		return errors.New("daemon requires --core-url with a Core WebSocket URL (e.g. wss://core.example.com/ws)")
	}
	if endpoint.Scheme == "ws" && endpoint.Hostname() != "localhost" {
		ip, err := netip.ParseAddr(endpoint.Hostname())
		if err != nil || ip.Zone() != "" || !ip.Unmap().IsLoopback() {
			return errors.New("remote daemon Core endpoints require wss://; ws:// is allowed only for loopback (localhost, 127.0.0.0/8, or [::1])")
		}
	}
	path, err := localchat.SocketPath()
	if err != nil {
		return err
	}
	store, err := body.NewStore(*stateDir)
	if err != nil {
		return err
	}
	mat, err := loadEnrollmentMaterial(store)
	if err != nil {
		return err
	}
	sessionStore, sid, err := localchat.OpenSessionStore(store.Dir(), localchat.SessionBinding{
		BodyID: mat.Record.BodyID, CoreID: mat.Record.CoreID,
		BodyKey: mat.Identity.Fingerprint(), CoreKey: enrollment.EncodeRawURL(mat.PublicKey),
	})
	if err != nil {
		return fmt.Errorf("open daemon chat state: %w", err)
	}
	defer sessionStore.Close()
	listener, cleanup, err := localchat.Listen(path)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dial := combinedDialer(*wsURL, body.Credentials{
		BodyID: mat.Record.BodyID, PrivateKey: mat.Identity.PrivateKey(),
		CoreID: mat.Record.CoreID, CorePublicKey: ed25519.PublicKey(mat.PublicKey),
	})

	requests := make(chan interaction.ChatRequest)
	localDone := make(chan error, 1)
	go func() {
		localDone <- serveLocalChat(ctx, listener, mat.Record.BodyID, requests)
		cancel()
	}()
	fmt.Fprintf(os.Stderr, "chat socket listening at %s (body_id=%s)\n", path, mat.Record.BodyID)
	chatErr := interaction.ServeDaemonChat(ctx, func(ctx context.Context) (interaction.Session, error) {
		sess, id, err := dial(ctx)
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "Core connection failed: %v\n", err)
			}
			return interaction.Session{}, err
		}
		fmt.Fprintf(os.Stderr, "connected to Core %s as body_id=%s (auth session=%s)\n", mat.Record.CoreID, mat.Record.BodyID, id)
		return sess, nil
	}, *doll, requests, interaction.DaemonSessionState{ID: sid, Persist: func(previous, next string) error {
		err := sessionStore.Update(previous, next)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cannot persist confirmed chat session change: %v\n", err)
		}
		return err
	}})
	cancel()
	return errors.Join(chatErr, <-localDone)
}
