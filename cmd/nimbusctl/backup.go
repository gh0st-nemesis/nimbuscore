package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/apiserver"
)

// backupFile is the on-disk format of nimbusctl backup: the store's
// decrypted entries plus enough context to tell backups apart.
type backupFile struct {
	Kind      string        `json:"kind"`
	Version   int           `json:"version"`
	CreatedAt time.Time     `json:"created_at"`
	Source    string        `json:"source"`
	Entries   []backupEntry `json:"entries"`
}

type backupEntry struct {
	Key   string `json:"key"`
	Value []byte `json:"value"` // base64 in JSON
}

const backupKind = "NimbusCoreBackup"

// largeMessages lets backups past gRPC's 4 MiB default through.
var largeMessages = grpc.WithDefaultCallOptions(
	grpc.MaxCallRecvMsgSize(apiserver.MaxMessageBytes),
	grpc.MaxCallSendMsgSize(apiserver.MaxMessageBytes),
)

func newBackupCmd() *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Save every object of the cluster to a file",
		Long: "Writes all objects of the cluster (deployments, services, secrets, volumes, ...) to a JSON file.\n" +
			"The file holds secrets in clear text: it is created readable by you only (0600); store it accordingly.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if out == "" {
				out = "nimbus-backup-" + time.Now().Format("20060102-150405") + ".json"
			}
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName}, largeMessages)
			if err != nil {
				return err
			}
			defer conn.Close()

			data, err := v1.NewBackupServiceClient(conn).CreateBackup(ctx, &v1.CreateBackupRequest{})
			if err != nil {
				return err
			}
			f := backupFile{Kind: backupKind, Version: 1, CreatedAt: time.Now().UTC(), Source: controlPlaneAddr}
			for _, e := range data.GetEntries() {
				f.Entries = append(f.Entries, backupEntry{Key: e.GetKey(), Value: e.GetValue()})
			}
			b, err := json.MarshalIndent(f, "", "  ")
			if err != nil {
				return err
			}
			// O_EXCL: never overwrite an earlier backup by accident.
			fh, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return fmt.Errorf("create %s: %w", out, err)
			}
			if _, err := fh.Write(append(b, '\n')); err != nil {
				fh.Close()
				return err
			}
			if err := fh.Close(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "backup written to %s (%d objects)\n", out, len(f.Entries))
			printBackupSummary(cmd.OutOrStdout(), f.Entries)
			fmt.Fprintln(cmd.ErrOrStderr(), "note: the file contains secrets in clear text, keep it somewhere safe")
			return nil
		},
	}
	cmd.Flags().StringVarP(&out, "output", "o", "", "file to write (default nimbus-backup-<date>.json; never overwritten)")
	return cmd
}

func newRestoreCmd() *cobra.Command {
	var file string
	var yes, dryRun bool
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Restore the objects saved by nimbusctl backup",
		Long: "Writes every object of a backup file back into the cluster. Objects with the same name are\n" +
			"overwritten; objects created since the backup are kept. Asks for confirmation unless --yes.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := readBackupFile(file)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %d objects, taken %s from %s\n", file, len(f.Entries), f.CreatedAt.Local().Format(time.DateTime), f.Source)
			printBackupSummary(cmd.OutOrStdout(), f.Entries)
			if dryRun {
				return nil
			}
			if !yes && !confirm(cmd.InOrStdin(), cmd.OutOrStdout(), fmt.Sprintf("Overwrite these %d objects on %s?", len(f.Entries), controlPlaneAddr)) {
				return fmt.Errorf("restore cancelled")
			}

			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName}, largeMessages)
			if err != nil {
				return err
			}
			defer conn.Close()

			req := &v1.RestoreBackupRequest{Backup: &v1.BackupData{}}
			for _, e := range f.Entries {
				req.Backup.Entries = append(req.Backup.Entries, &v1.BackupEntry{Key: e.Key, Value: e.Value})
			}
			resp, err := v1.NewBackupServiceClient(conn).RestoreBackup(ctx, req)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d objects restored\n", resp.GetRestoredCount())
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "backup file written by nimbusctl backup")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only show what the file contains")
	cmd.MarkFlagRequired("file") //nolint:errcheck
	return cmd
}

func readBackupFile(path string) (*backupFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f backupFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s is not a nimbusctl backup: %w", path, err)
	}
	if f.Kind != backupKind {
		return nil, fmt.Errorf("%s is not a nimbusctl backup (kind %q)", path, f.Kind)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported backup version %d (this nimbusctl reads version 1)", path, f.Version)
	}
	for _, e := range f.Entries {
		if !strings.HasPrefix(e.Key, "/registry/") {
			return nil, fmt.Errorf("%s: unexpected key %q", path, e.Key)
		}
	}
	return &f, nil
}

// printBackupSummary counts objects per kind (/registry/<kind>/...).
func printBackupSummary(w io.Writer, entries []backupEntry) {
	counts := map[string]int{}
	for _, e := range entries {
		kind := strings.SplitN(strings.TrimPrefix(e.Key, "/registry/"), "/", 2)[0]
		counts[kind]++
	}
	kinds := make([]string, 0, len(counts))
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, k := range kinds {
		fmt.Fprintf(tw, "  %s\t%d\n", k, counts[k])
	}
	tw.Flush() //nolint:errcheck
}

func confirm(in io.Reader, out io.Writer, question string) bool {
	fmt.Fprintf(out, "%s [y/N] ", question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "o", "oui":
		return true
	}
	return false
}
