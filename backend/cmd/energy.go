package cmd

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/chrishrb/noonside/internal/app"
	"github.com/chrishrb/noonside/internal/platform/config"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	energySystem  string
	energyFrom    string
	energyTo      string
	energyApply   bool
	energyVerbose bool
)

var energyCmd = &cobra.Command{
	Use:   "energy",
	Short: "Maintain stored daily energy",
}

var energyRepairCmd = &cobra.Command{
	Use:   "repair --system ID [--from DATE] [--to DATE] [--apply]",
	Short: "Lower days booked with the previous day's counter, from the stored minute data",
	Long: `Some inverters keep the previous day's eday counter overnight, and before
the importer recognised that, such days were booked with the previous day's
total. This recomputes every day that still has minute data from its counter
(see telemetry.CounterEnergy) and lowers the stored device value where the
counter was carried over or reset and the stored value is higher. Manual
corrections are not touched. Without --apply it only lists the days.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, _ []string) error {
		systemID, err := uuid.Parse(energySystem)
		if err != nil {
			return fmt.Errorf("--system: not a uuid: %q", energySystem)
		}
		config.ReadConfig()
		ctx := context.Background()
		d, err := app.OpenDB(ctx)
		if err != nil {
			return err
		}
		defer d.Close()
		m := app.NewModules(d, app.Deps{})
		sys, err := m.Systems.GetSystem(ctx, systemID)
		if err != nil {
			return err
		}
		loc := sys.Loc()
		now := time.Now().In(loc)
		from := time.Date(now.Year()-1, time.January, 1, 0, 0, 0, 0, loc)
		if c := sys.MinuteCutoff(now); c != nil {
			from = *c
		}
		to := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
		parse := func(s string) (time.Time, error) { return time.ParseInLocation(time.DateOnly, s, loc) }
		if energyFrom != "" {
			if from, err = parse(energyFrom); err != nil {
				return fmt.Errorf("--from: %w", err)
			}
		}
		if energyTo != "" {
			t, err := parse(energyTo)
			if err != nil {
				return fmt.Errorf("--to: %w", err)
			}
			to = t.AddDate(0, 0, 1)
		}
		names := map[uuid.UUID]string{}
		invs, err := m.Systems.ListInverters(ctx, systemID)
		if err != nil {
			return err
		}
		for _, inv := range invs {
			names[inv.ID] = inv.Name
		}

		days, err := m.Telemetry.RepairDailyEnergy(ctx, systemID, loc, from, to, energyApply)
		if err != nil {
			return err
		}
		type sum struct {
			days       int
			before, wh float64
		}
		per := map[uuid.UUID]*sum{}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		if energyVerbose {
			_, _ = fmt.Fprintln(w, "DAY\tINVERTER\tSTORED kWh\tCOUNTER kWh")
		}
		for _, d := range days {
			s := per[d.InverterID]
			if s == nil {
				s = &sum{}
				per[d.InverterID] = s
			}
			s.days++
			s.before += d.StoredWh
			s.wh += d.CounterWh
			if energyVerbose {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%.3f\t%.3f\n", d.Day.Format(time.DateOnly), names[d.InverterID], d.StoredWh/1000, d.CounterWh/1000)
			}
		}
		if energyVerbose {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintln(w, "INVERTER\tDAYS\tSTORED kWh\tCOUNTER kWh\tDIFF kWh")
		for _, inv := range invs {
			if s := per[inv.ID]; s != nil {
				_, _ = fmt.Fprintf(w, "%s\t%d\t%.1f\t%.1f\t%.1f\n", inv.Name, s.days, s.before/1000, s.wh/1000, (s.wh-s.before)/1000)
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
		verb := "would lower"
		if energyApply {
			verb = "lowered"
		}
		fmt.Fprintf(os.Stderr, "%s %d days between %s and %s\n", verb, len(days),
			from.Format(time.DateOnly), to.AddDate(0, 0, -1).Format(time.DateOnly))
		return nil
	},
}

func init() {
	rootCmd.AddCommand(energyCmd)
	energyCmd.AddCommand(energyRepairCmd)
	energyRepairCmd.Flags().StringVar(&energySystem, "system", "", "system id (required)")
	energyRepairCmd.Flags().StringVar(&energyFrom, "from", "", "first local day (default: the minute data retention cutoff)")
	energyRepairCmd.Flags().StringVar(&energyTo, "to", "", "last local day (default: today)")
	energyRepairCmd.Flags().BoolVar(&energyApply, "apply", false, "write the changes (default: only list them)")
	energyRepairCmd.Flags().BoolVarP(&energyVerbose, "verbose", "v", false, "list every day")
	_ = energyRepairCmd.MarkFlagRequired("system")
}
