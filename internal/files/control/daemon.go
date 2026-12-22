package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/mover"
	"sacabox/internal/files/peercred"
	"sacabox/internal/files/service"
	"sacabox/internal/files/web"
	"sacabox/internal/manifest"
)

// UIListener returns the web UI's socket (passed by systemd), or nil to serve no UI; tests replace it.
var UIListener = web.SystemdListener

// GarageWait is how long the daemon waits for Garage at start before failing (systemd restarts it).
var GarageWait = 60 * time.Second

// Run is `sacabox files-daemon`: reconcile Garage with the manifest, then serve the control
// API. The control socket appears only once the startup reconcile is done, so the CLI
// reports "not running" until the daemon can actually answer.
func Run(ctx context.Context, m *manifest.Manifest, log *slog.Logger) error {
	f := m.Files
	if !f.Enable {
		return errors.New("services.sacabox.files.enable is false in the manifest")
	}
	hostUID, err := peercred.LookupUID(m.User)
	if err != nil {
		return err
	}
	if _, err := peercred.LookupUID(f.FilesUser); err != nil {
		return err
	}
	moverUID, err := peercred.LookupUID(f.MoverUser)
	if err != nil {
		return err
	}
	token, err := credential("admin-token")
	if err != nil {
		return err
	}
	// taken before anything else, so a wrong socket stops the daemon at once
	ui, err := UIListener(f.UI.Port)
	if err != nil {
		return err
	}
	if ui == nil {
		log.Warn("no UI socket from systemd (sacabox-files.socket): serving the control API only")
	} else {
		defer ui.Close()
	}
	stateDir := "/var/lib/sacabox-files"
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		stateDir = strings.Split(d, ":")[0]
	}
	svc := service.New(f, garage.NewAdmin(f.Garage.AdminSocket, token), stateDir, log)
	// only a peer running as the mover's user is ever asked to touch a guest
	svc.Mover = mover.NewClient(f.MoverSocket, moverUID)
	start := time.Now()
	if err := svc.Start(ctx, GarageWait); err != nil {
		return err
	}
	l, err := peercred.Listen(f.ControlSocket)
	if err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	log.Info("sacabox-files ready", "compartments", len(f.Compartments), "startup", time.Since(start).Round(time.Millisecond))
	srv := &Server{S: svc, Log: log, Allowed: func(uid uint32) bool { return uid == hostUID || uid == 0 }}
	if ui == nil {
		return srv.Serve(ctx, l)
	}
	auth := web.NewAuth(f.UI.Port)
	srv.Login = auth
	w := &web.Server{S: svc, Auth: auth, Audit: svc.Audit, Log: log, Port: f.UI.Port, MaxEntries: f.MaxEntries, HostUID: hostUID}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	uiDone := make(chan error, 1)
	go func() { uiDone <- w.Serve(ctx, ui) }()
	err = srv.Serve(ctx, l)
	cancel()
	if uerr := <-uiDone; err == nil && uerr != nil {
		err = fmt.Errorf("web UI: %w", uerr)
	}
	return err
}

// credential reads a secret handed over by systemd's LoadCredential (never argv or environment).
func credential(name string) (string, error) {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return "", fmt.Errorf("credential %s: CREDENTIALS_DIRECTORY is not set (run by sacabox-files.service)", name)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	return strings.TrimSpace(string(data)), nil
}
