package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/maxiofs/maxiofs/internal/recovery"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// newRecoverCmd builds the offline disaster-recovery subcommand: it rebuilds
func newRecoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "Rebuild the metadata store from the filesystem (disaster recovery)",
		Long: `Rebuilds the Pebble metadata store from the on-disk object tree — the
recovery path for "metadata database lost or corrupt, object files intact".

Buckets are recreated from their .maxiofs-bucket markers, with the settings
each marker keeps, objects and versions from each file's .metadata sidecar. With --recovery-bundle the
encryption keys are restored into the auth database and every encrypted
object's wrapped DEK is verified against them.

The objects are read from <data-dir>/objects, or from --storage-root when
storage.root puts them elsewhere.

The rebuild always writes into a FRESH directory (default:
<data-dir>/metadata-recovered) and never touches an existing store. After a
successful run, stop everything, move the corrupt store aside, rename the
recovered directory to <data-dir>/metadata and start the server.

A run that stops (Ctrl+C, crash, power loss) continues where it stopped when
it is run again with the same --data-dir, --storage-root, --out-db and
--recovery-bundle. Its progress is kept in <out-db>.progress until the run
ends.

Run with the server STOPPED.`,
		Example: `  maxiofs recover --data-dir /var/lib/maxiofs --recovery-bundle /safe/maxiofs-recovery-bundle.json
  maxiofs recover --data-dir /var/lib/maxiofs --recovery-bundle bundle.json --passphrase-file /safe/pass.txt --dry-run`,
		RunE: runRecover,
	}

	cmd.Flags().String("recovery-bundle", "", "Path to the KEK recovery bundle (required to verify/serve encrypted objects)")
	cmd.Flags().String("passphrase-file", "", "File containing the bundle passphrase (otherwise prompted)")
	cmd.Flags().String("storage-root", "", "Object storage directory (defaults to <data-dir>/objects)")
	cmd.Flags().String("out-db", "", "Directory for the rebuilt metadata store (default: <data-dir>/metadata-recovered)")
	cmd.Flags().Bool("dry-run", false, "Walk and verify without writing anything")
	cmd.Flags().Bool("verbose", false, "Log every recovered object")

	return cmd
}

func runRecover(cmd *cobra.Command, args []string) error {
	dataDir, _ := cmd.Flags().GetString("data-dir")
	if dataDir == "" {
		return fmt.Errorf("--data-dir is required")
	}
	opts := recovery.Options{DataDir: dataDir}
	opts.BundlePath, _ = cmd.Flags().GetString("recovery-bundle")
	opts.ObjectsRoot, _ = cmd.Flags().GetString("storage-root")
	opts.OutDB, _ = cmd.Flags().GetString("out-db")
	opts.DryRun, _ = cmd.Flags().GetBool("dry-run")
	opts.Verbose, _ = cmd.Flags().GetBool("verbose")
	passphraseFile, _ := cmd.Flags().GetString("passphrase-file")

	var err error
	if opts.Passphrase, err = bundlePassphrase(opts.BundlePath, passphraseFile, cmd.ErrOrStderr()); err != nil {
		return err
	}
	report, err := recovery.Run(opts)
	if err != nil {
		return err
	}
	printRecoveryReport(cmd.OutOrStdout(), report, opts.DryRun)
	if len(report.Failures) > 0 {
		return fmt.Errorf("recovery completed with %d failure(s) — review the report above", len(report.Failures))
	}
	return nil
}

// bundlePassphrase is the passphrase of the bundle at bundlePath, read from
// passphraseFile or asked for on the terminal. Without a bundle there is none,
// and warn is told what that leaves out.
func bundlePassphrase(bundlePath, passphraseFile string, warn io.Writer) (string, error) {
	if bundlePath == "" {
		fmt.Fprintln(warn, "WARNING: no --recovery-bundle given — encrypted objects will be indexed but cannot be verified or served until the keys are restored.")
		return "", nil
	}
	if passphraseFile == "" {
		return askPassphrase(warn)
	}
	data, err := os.ReadFile(passphraseFile)
	if err != nil {
		return "", fmt.Errorf("failed to read passphrase file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// askPassphrase reads the bundle passphrase from the terminal, without echo.
func askPassphrase(prompt io.Writer) (string, error) {
	fmt.Fprint(prompt, "Recovery bundle passphrase: ")
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(prompt)
	if err != nil {
		return "", fmt.Errorf("failed to read passphrase: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// recoveryNextSteps is what to do with the store a recovery rebuilt, %s.
const recoveryNextSteps = `Next steps:
  1. Move the corrupt store aside:  mv <data-dir>/metadata <data-dir>/metadata.corrupt
  2. Activate the recovered store:  mv %s <data-dir>/metadata
  3. Start the server. Buckets and objects are back, with the settings each
     bucket's marker keeps. Users and permissions live in the database; the
     settings of a bucket whose marker has none are re-applied by the admin.

Note: delete markers exist only in the metadata store, so versioned objects
whose latest "version" was a deletion come back VISIBLE (recovery is biased
towards recovering data). Re-delete them if the deletion should stand.
`

func printRecoveryReport(w io.Writer, report *recovery.Report, dryRun bool) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "=== Recovery report ===")
	fmt.Fprintf(w, "Buckets:               %d (%d with their settings from the marker)\n", report.Buckets, report.BucketSettings)
	fmt.Fprintf(w, "Objects:               %d (+ %d versions)\n", report.Objects, report.Versions)
	fmt.Fprintf(w, "Encrypted (verified):  %d\n", report.EncryptedVerified)
	fmt.Fprintf(w, "Encrypted (unverified):%d\n", report.EncryptedUnverified)
	fmt.Fprintf(w, "Legacy encrypted:      %d\n", report.LegacyEncrypted)
	fmt.Fprintf(w, "Customer key (SSE-C):  %d\n", report.CustomerKey)
	fmt.Fprintf(w, "Plaintext:             %d\n", report.Plaintext)
	fmt.Fprintf(w, "Skipped files:         %d\n", report.Skipped)
	fmt.Fprintf(w, "Encryption keys restored: %d\n", report.KEKsRestored)
	printFailures(w, report.Failures, len(report.Failures))
	if dryRun {
		fmt.Fprintln(w, "\nDry run — nothing was written.")
		return
	}
	fmt.Fprintf(w, "\nRebuilt metadata store: %s\n", report.OutDB)
	fmt.Fprintf(w, recoveryNextSteps, report.OutDB)
}
