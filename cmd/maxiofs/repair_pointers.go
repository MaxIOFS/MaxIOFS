package main

import (
	"fmt"
	"io"

	"github.com/maxiofs/maxiofs/internal/recovery"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

// newRepairPointersCmd rebuilds the latest-object pointers (obj:bucket:key)
// the faulty reconcile deleted, from the per-version entries. It only adds
// missing pointers and never touches object files. Run it with the server
// stopped.
func newRepairPointersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repair-pointers",
		Short: "Rebuild deleted latest-object pointers from surviving version entries",
		Long: `Rebuilds the obj:bucket:key "latest" pointers that a faulty metadata
reconcile deleted, using the per-version entries (version:bucket:key:versionID)
that were NOT deleted — a separate keyspace carrying the full object metadata
including Object Lock retention/legal-hold.

The operation is strictly ADDITIVE: it only writes pointers that are currently
MISSING, copying them from the latest surviving version. It never deletes any
key, never modifies a version entry, and never touches object files on disk.
Object Lock / immutability is preserved because it is copied from the version
entry.

Run with the server STOPPED. Use --dry-run first to see how many pointers would
be rebuilt without changing anything.`,
		Example: `  maxiofs repair-pointers --data-dir /var/lib/maxiofs --dry-run
  maxiofs repair-pointers --data-dir /var/lib/maxiofs`,
		RunE: runRepairPointers,
	}
	cmd.Flags().Bool("dry-run", false, "Scan and report without writing anything")
	cmd.Flags().Bool("drop-orphans", false, "Also remove version entries that name no bucket")
	return cmd
}

func runRepairPointers(cmd *cobra.Command, args []string) error {
	dataDir, _ := cmd.Flags().GetString("data-dir")
	if dataDir == "" {
		return fmt.Errorf("--data-dir is required")
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	dropOrphans, _ := cmd.Flags().GetBool("drop-orphans")

	report, err := recovery.RepairLatestPointers(dataDir, dryRun, dropOrphans, logrus.StandardLogger())
	if report != nil {
		printRepairReport(cmd.OutOrStdout(), report, dryRun)
	}
	if err != nil {
		return err
	}
	if len(report.Failures) > 0 {
		return fmt.Errorf("repair completed with %d failure(s) — review the report above", len(report.Failures))
	}
	return nil
}

func printRepairReport(w io.Writer, report *recovery.RepairReport, dryRun bool) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "=== Pointer repair report ===")
	fmt.Fprintf(w, "Version entries scanned:   %d\n", report.VersionKeysScanned)
	fmt.Fprintf(w, "Distinct objects:          %d\n", report.DistinctObjects)
	fmt.Fprintf(w, "Pointers already present:  %d\n", report.PointersPresent)
	if dryRun {
		fmt.Fprintf(w, "Pointers that WOULD be rebuilt: %d\n", report.PointersRebuilt)
	} else {
		fmt.Fprintf(w, "Pointers rebuilt:          %d\n", report.PointersRebuilt)
	}
	fmt.Fprintf(w, "Latest = delete marker (left absent): %d\n", report.DeleteMarkerLatest)
	printOrphans(w, report)
	printFailures(w, report.Failures, 20)
	if dryRun {
		fmt.Fprintln(w, "\nDry run — nothing was written. Re-run without --dry-run to apply.")
	} else {
		fmt.Fprintln(w, "\nDone. Start the server; recovered objects list and download normally.")
	}
}

// printOrphans lists the version entries that name no bucket, and what became
// of them.
func printOrphans(w io.Writer, report *recovery.RepairReport) {
	if len(report.Orphans) == 0 {
		return
	}
	fmt.Fprintf(w, "\nVersion entries naming no bucket (%d): unreachable, and no pointer can be\n", len(report.Orphans))
	if report.OrphansDropped > 0 {
		fmt.Fprintf(w, "rebuilt from them. Removed %d.\n", report.OrphansDropped)
	} else {
		fmt.Fprintln(w, "rebuilt from them. Remove them with --drop-orphans.")
	}
	for _, o := range report.Orphans {
		fmt.Fprintf(w, "  %s\n", o)
	}
}

// printFailures lists the first shown of failures, and how many it left out.
func printFailures(w io.Writer, failures []string, shown int) {
	if len(failures) == 0 {
		return
	}
	fmt.Fprintf(w, "FAILURES (%d):\n", len(failures))
	shown = min(shown, len(failures))
	for _, f := range failures[:shown] {
		fmt.Fprintf(w, "  - %s\n", f)
	}
	if left := len(failures) - shown; left > 0 {
		fmt.Fprintf(w, "  ... and %d more\n", left)
	}
}
