package settings

import (
	"context"
	"testing"

	"gitpit/internal/db"
)

func TestRoundtripAndValidation(t *testing.T) {
	pool := db.TestPool(t)
	ctx := context.Background()
	got, err := Get(ctx, pool)
	if err != nil || got != Defaults() {
		t.Fatalf("defaults: %+v %v", got, err)
	}
	if got.PagesEnabled {
		t.Fatal("pages_enabled must default to off")
	}
	in := Defaults()
	in.AllowAnonymousMRs, in.VMAllowTCG, in.CIRetentionDays, in.CIJobCPUs, in.RegistryQuotaMB, in.PagesEnabled = true, true, 30, 4, 500, true
	if err := Save(ctx, pool, in); err != nil {
		t.Fatal(err)
	}
	if got, _ = Get(ctx, pool); got != in {
		t.Fatalf("roundtrip: %+v", got)
	}
	var v string // the key the CI retention job reads
	pool.QueryRow(ctx, `SELECT value FROM settings WHERE key='ci_retention_days'`).Scan(&v)
	if v != "30" {
		t.Fatalf("ci_retention_days=%q", v)
	}
	bad := in
	bad.RegistryQuotaMB = -1
	if bad.Validate() == nil {
		t.Fatal("negative quota accepted")
	}
	bad = in
	bad.CIRetentionDays = 0
	if Save(ctx, pool, bad) == nil {
		t.Fatal("zero retention accepted")
	}
	bad = in
	bad.AnonMaxPushBytes = -1
	if bad.Validate() == nil {
		t.Fatal("negative size accepted")
	}
	pool.Exec(ctx, `UPDATE settings SET value='garbage' WHERE key='ci_job_cpus'`)
	if got, _ = Get(ctx, pool); got.CIJobCPUs != 2 {
		t.Fatalf("garbage should fall back to default, got %d", got.CIJobCPUs)
	}
}
