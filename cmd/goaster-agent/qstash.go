package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"goaster/internal/qstash"
	"goaster/internal/telegram"
)

func runQStashLogin(ctx context.Context, output io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	owner, err := telegram.MigrationRecipient()
	if err != nil {
		return err
	}
	if err := qstash.Login(ctx, home, owner, output); err != nil {
		return err
	}
	_, err = fmt.Fprintln(output, "Upstash sign-in saved. Verify it by listing QStash schedules in the paired private Telegram chat.")
	return err
}
