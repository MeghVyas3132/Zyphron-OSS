package db

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// How long metric points are kept, by the minute and by the hour.
const (
	KeepMinutes = 7 * 24 * time.Hour
	KeepHours   = 366 * 24 * time.Hour
)

const metricCols = `at, subject, cpu, cpu_max, throttled, mem, mem_max, mem_limit, net_rx, net_tx, disk_read, disk_write,
	copies, restarts, oom, requests, errors, latency, disk_used, disk_total, pressure`

// metricSteps adds the points of $1..$2 up to steps of $3 seconds. Averages are
// over the points there are; histograms add up bucket by bucket.
func metricSteps(from, where string) string {
	return `with p as (
		select date_bin(make_interval(secs => $3), at, 'epoch') as step, * from ` + from + ` where at >= $1 and at < $2` + where + `
	), l as (
		select step, subject, array_agg(n order by i) as latency from (
			select step, subject, i, sum(n)::bigint as n from p, unnest(p.latency) with ordinality as u(n, i) group by 1, 2, 3
		) b group by 1, 2
	), s as (
		select step, subject, avg(cpu) as cpu, max(cpu_max) as cpu_max, sum(throttled) as throttled, avg(mem)::bigint as mem,
			max(mem_max) as mem_max, max(mem_limit) as mem_limit, sum(net_rx)::bigint as net_rx, sum(net_tx)::bigint as net_tx,
			sum(disk_read)::bigint as disk_read, sum(disk_write)::bigint as disk_write, max(copies) as copies,
			sum(restarts)::int as restarts, sum(oom)::int as oom, sum(requests)::bigint as requests, sum(errors)::bigint as errors,
			max(disk_used) as disk_used, max(disk_total) as disk_total, max(pressure) as pressure
		from p group by 1, 2
	) select s.step as at, s.subject, cpu, cpu_max, throttled, mem, mem_max, mem_limit, net_rx, net_tx, disk_read, disk_write,
		copies, restarts, oom, requests, errors, l.latency, disk_used, disk_total, pressure
	from s left join l on l.step = s.step and l.subject = s.subject`
}

// PutMetrics stores minutes; those already stored stay as they are.
func (d *DB) PutMetrics(ctx context.Context, ps []plan.MetricPoint) error {
	b, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	_, err = d.pool.Exec(ctx, `insert into metrics_minute (`+metricCols+`)
		select at, subject, coalesce(cpu, 0), coalesce(cpu_max, 0), coalesce(throttled, 0), coalesce(mem, 0), coalesce(mem_max, 0),
			coalesce(mem_limit, 0), coalesce(net_rx, 0), coalesce(net_tx, 0), coalesce(disk_read, 0), coalesce(disk_write, 0),
			coalesce(copies, 0), coalesce(restarts, 0), coalesce(oom, 0), coalesce(requests, 0), coalesce(errors, 0), latency,
			coalesce(disk_used, 0), coalesce(disk_total, 0), coalesce(pressure, 0)
		from jsonb_populate_recordset(null::metrics_minute, $1::jsonb) on conflict do nothing`, string(b))
	return err
}

// RollMetrics adds up the hours from since to now. Adding one up again is
// harmless, so an hour still running, or one whose minutes came late, is right
// after the next time.
func (d *DB) RollMetrics(ctx context.Context, since, now time.Time) error {
	from := since.Truncate(time.Hour)
	if oldest := now.Add(-KeepMinutes).Truncate(time.Hour).Add(time.Hour); from.Before(oldest) {
		from = oldest // the hour before is half gone
	}
	_, err := d.pool.Exec(ctx, `insert into metrics_hour (`+metricCols+`) `+metricSteps("metrics_minute", "")+`
		on conflict (subject, at) do update set (cpu, cpu_max, throttled, mem, mem_max, mem_limit, net_rx, net_tx, disk_read, disk_write,
			copies, restarts, oom, requests, errors, latency, disk_used, disk_total, pressure) =
			(excluded.cpu, excluded.cpu_max, excluded.throttled, excluded.mem, excluded.mem_max, excluded.mem_limit, excluded.net_rx,
			excluded.net_tx, excluded.disk_read, excluded.disk_write, excluded.copies, excluded.restarts, excluded.oom, excluded.requests,
			excluded.errors, excluded.latency, excluded.disk_used, excluded.disk_total, excluded.pressure)`,
		from, now, time.Hour.Seconds())
	if err != nil {
		return fmt.Errorf("add up the hours: %w", err)
	}
	return nil
}

// Metrics reads subject's points between from and to in steps, oldest first.
// Steps without a point are missing. Whole hours come from the hourly points.
func (d *DB) Metrics(ctx context.Context, subject string, from, to time.Time, step time.Duration) ([]plan.MetricPoint, error) {
	table := "metrics_minute"
	if step >= time.Hour {
		table = "metrics_hour"
	}
	rows, err := d.pool.Query(ctx, metricSteps(table, " and subject = $4")+" order by 1", from.Truncate(step), to, step.Seconds(), subject)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanMetric)
}

// LatestMetrics is each subject's last minute, if it is younger than age.
func (d *DB) LatestMetrics(ctx context.Context, now time.Time, age time.Duration) ([]plan.MetricPoint, error) {
	rows, err := d.pool.Query(ctx, `select distinct on (subject) `+metricCols+` from metrics_minute where at >= $1 and at <= $2
		order by subject, at desc`, now.Add(-age), now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanMetric)
}

func scanMetric(r pgx.CollectableRow) (p plan.MetricPoint, err error) {
	err = r.Scan(&p.At, &p.Subject, &p.CPU, &p.CPUMax, &p.Throttled, &p.Mem, &p.MemMax, &p.MemLimit, &p.NetRx, &p.NetTx, &p.DiskRead,
		&p.DiskWrite, &p.Copies, &p.Restarts, &p.OOM, &p.Requests, &p.Errors, &p.Latency, &p.DiskUsed, &p.DiskTotal, &p.Pressure)
	return p, err
}
