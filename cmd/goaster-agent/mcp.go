package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"goaster/internal/mcpclient"
	"goaster/internal/telegram"
)

func runMCPLogin(ctx context.Context, server string, output io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	owner, err := telegram.MigrationRecipient()
	if err != nil {
		return err
	}
	if err := mcpclient.Login(ctx, home, server, owner, output); err != nil {
		return err
	}
	_, err = fmt.Fprintln(output, "MCP sign-in saved. Verify the configured integration in the paired private Telegram chat.")
	return err
}
