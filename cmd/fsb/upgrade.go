package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"time"

	"EverythingSuckz/fsb/internal/upgrade"

	"github.com/spf13/cobra"
)

const repoURL = "https://github.com/EverythingSuckz/TG-FileStreamBot"

var upgradeCmd = &cobra.Command{
	Use:          "upgrade",
	Short:        "Replace this program with the latest release.",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	// main prints the error
	SilenceErrors: true,
	RunE:          runUpgrade,
}

func init() {
	upgradeCmd.Flags().Bool("check", false, "Only show if there is a new version")
}

func runUpgrade(cmd *cobra.Command, args []string) error {
	// the image has no certificates to ask GitHub with
	if inContainer() {
		return errors.New("this runs in a container, pull the new image instead: docker pull ghcr.io/everythingsuckz/fsb")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	releases := upgrade.Releases{URL: repoURL, OS: runtime.GOOS, Arch: runtime.GOARCH}
	tag, err := releases.Latest(ctx)
	if err != nil {
		return err
	}
	if !upgrade.IsNewer(tag, versionString) {
		fmt.Printf("You already have the latest version (%s).\n", versionString)
		return nil
	}
	fmt.Printf("%s is available, you have v%s.\nWhat's new: %s/releases/tag/%s\n", tag, versionString, repoURL, tag)
	if check, _ := cmd.Flags().GetBool("check"); check {
		return nil
	}

	target, err := os.Executable()
	if err != nil {
		return err
	}
	if target, err = filepath.EvalSymlinks(target); err != nil {
		return err
	}
	fmt.Println("Downloading...")
	if err := releases.Install(ctx, tag, target); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w\nrun it again with sudo or as administrator", err)
		}
		return err
	}
	fmt.Printf("Upgraded to %s. Restart the bot to use it.\n", tag)
	return nil
}

func inContainer() bool {
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		return true
	}
	for _, file := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(file); err == nil {
			return true
		}
	}
	return false
}
