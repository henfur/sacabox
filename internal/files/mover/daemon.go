package mover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"sacabox/internal/files/peercred"
	"sacabox/internal/incus"
	"sacabox/internal/manifest"
)

// Run is `sacabox files-mover`: serve the mover RPC to sacabox-files until ctx ends. deny logs
// refusals (aggregated).
func Run(ctx context.Context, m *manifest.Manifest, log *slog.Logger, deny func(iface, reason, peer string)) error {
	f := m.Files
	if !f.Enable {
		return errors.New("services.sacabox.files.enable is false in the manifest")
	}
	if _, err := peercred.LookupUID(m.User); err != nil {
		return err
	}
	if _, err := peercred.LookupUID(f.MoverUser); err != nil {
		return err
	}
	filesUID, err := peercred.LookupUID(f.FilesUser)
	if err != nil {
		return err
	}
	s, err := incus.Connect()
	if err != nil {
		return err
	}
	l, err := peercred.Listen(f.MoverSocket)
	if err != nil {
		return fmt.Errorf("mover socket: %w", err)
	}
	log.Info("sacabox-files-mover ready", "machines", len(f.Compartments))
	srv := &Server{Incus: s, Manifest: m, Log: log, Deny: deny,
		Allowed: func(uid uint32) bool { return uid == filesUID }}
	return srv.Serve(ctx, l)
}
