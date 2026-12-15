// Package db exposes operator-only dqlite backup and recovery commands.
package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/caesium-cloud/caesium/internal/dbbackup"
	"github.com/spf13/cobra"
)

var Cmd = newCommand()

func newCommand() *cobra.Command {
	root := &cobra.Command{Use: "db", Short: "Back up and restore embedded dqlite databases"}
	var socket, output, input, keyFile, target string
	var machine bool
	root.PersistentFlags().BoolVar(&machine, "json", false, "Write a JSON summary to stdout")
	result := func(cmd *cobra.Command, info dbbackup.Summary, err error) error {
		if err != nil {
			return err
		}
		if machine {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(info)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s complete (%d databases, CAESIUM_DATABASE_SHARDS=%d, %d bytes, SHA-256 %s)\n", cmd.CommandPath(), len(info.Databases), info.Shards, info.Bytes, info.SHA256)
		return err
	}
	backup := &cobra.Command{Use: "backup", Short: "Export an encrypted snapshot from a running member", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if socket == "" || output == "" {
			return errors.New("backup requires --socket or CAESIUM_BACKUP_SOCKET and --output")
		}
		cmd.SilenceUsage = true
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
		defer cancel()
		info, err := dbbackup.Backup(ctx, socket, output)
		return result(cmd, info, err)
	}}
	backup.Flags().StringVar(&socket, "socket", os.Getenv("CAESIUM_BACKUP_SOCKET"), "Local server backup socket")
	backup.Flags().StringVar(&output, "output", "", "New file or s3://bucket/key")
	restore := &cobra.Command{Use: "restore", Short: "Restore an archive into a new single-voter data directory", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if input == "" || keyFile == "" || target == "" {
			return errors.New("restore requires --input, --data-dir and --key-file or CAESIUM_BACKUP_KEY_FILE")
		}
		cmd.SilenceUsage = true
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Hour)
		defer cancel()
		info, err := dbbackup.Restore(ctx, input, keyFile, target)
		return result(cmd, info, err)
	}}
	restore.Flags().StringVar(&input, "input", "", "Backup file or s3://bucket/key")
	restore.Flags().StringVar(&target, "data-dir", "", "New directory for the restored member")
	restore.Flags().StringVar(&keyFile, "key-file", os.Getenv("CAESIUM_BACKUP_KEY_FILE"), "File containing the 64-hex-digit encryption key")
	root.AddCommand(backup, restore)
	return root
}
