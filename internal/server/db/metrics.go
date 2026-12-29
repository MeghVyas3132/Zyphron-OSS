package db

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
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

// lateMinutes is the oldest minute that was stored since the hours were last
// added up: an agent sends what it kept while the server was away, up to two
// days of it.
type lateMinutes struct {
	mu     sync.Mutex
	oldest time.Time
}

func (l *lateMinutes) add(at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !at.IsZero() && (l.oldest.IsZero() || at.Before(l.oldest)) {
		l.oldest = at
	}
}

// take returns the oldest minute, zero for none, and forgets it.
func (l *lateMinutes) take() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := l.oldest
	l.oldest = time.Time{}
	return at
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
	if err != nil {
		return err
	}
	for _, p := range ps {
		d.late.add(p.At)
	}
	return nil
}

// RollMetrics adds up the hours from since to now, and from the oldest minute
// that came since the last time if that is earlier. Adding one up again is
// harmless, so an hour still running, or one whose minutes came late, is right
// after the next time.
func (d *DB) RollMetrics(ctx context.Context, since, now time.Time) error {
	late := d.late.take()
	if !late.IsZero() && late.Before(since) {
		since = late
	}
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
		d.late.add(late)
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

// RequestCounts adds up each service's requests over window and over the short
// times the burn rules look at. Services without any are missing.
func (d *DB) RequestCounts(ctx context.Context, now time.Time, window time.Duration) (map[string]ops.Counts, error) {
	// The last hours are read by the minute: their sum may not be up to date.
	rows, err := d.pool.Query(ctx, `with p as (
			select subject, at, requests, errors, true as recent from metrics_minute where at >= $1 and at <= $3
			union all
			select subject, at, requests, errors, false from metrics_hour where at >= $2 and at < date_bin('1 hour', $1, 'epoch')
			union all
			select subject, at, requests, errors, false from metrics_minute where at >= date_bin('1 hour', $1, 'epoch') and at < $1
		) select substr(subject, 3), sum(requests)::bigint, sum(errors)::bigint,
			coalesce(sum(requests) filter (where recent and at >= $3 - interval '5 min'), 0)::bigint, coalesce(sum(errors) filter (where recent and at >= $3 - interval '5 min'), 0)::bigint,
			coalesce(sum(requests) filter (where recent and at >= $3 - interval '30 min'), 0)::bigint, coalesce(sum(errors) filter (where recent and at >= $3 - interval '30 min'), 0)::bigint,
			coalesce(sum(requests) filter (where recent and at >= $3 - interval '1 hour'), 0)::bigint, coalesce(sum(errors) filter (where recent and at >= $3 - interval '1 hour'), 0)::bigint,
			coalesce(sum(requests) filter (where recent), 0)::bigint, coalesce(sum(errors) filter (where recent), 0)::bigint
		from p where subject like 's/%' group by 1`, now.Add(-6*time.Hour), now.Add(-window), now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ops.Counts{}
	for rows.Next() {
		var name string
		var c ops.Counts
		if err := rows.Scan(&name, &c.Window.Requests, &c.Window.Errors, &c.Min5.Requests, &c.Min5.Errors, &c.Min30.Requests, &c.Min30.Errors,
			&c.Hour.Requests, &c.Hour.Errors, &c.Hour6.Requests, &c.Hour6.Errors); err != nil {
			return nil, err
		}
		out[name] = c
	}
	return out, rows.Err()
}

func scanMetric(r pgx.CollectableRow) (p plan.MetricPoint, err error) {
	err = r.Scan(&p.At, &p.Subject, &p.CPU, &p.CPUMax, &p.Throttled, &p.Mem, &p.MemMax, &p.MemLimit, &p.NetRx, &p.NetTx, &p.DiskRead,
		&p.DiskWrite, &p.Copies, &p.Restarts, &p.OOM, &p.Requests, &p.Errors, &p.Latency, &p.DiskUsed, &p.DiskTotal, &p.Pressure)
	return p, err
}

// Flow is what a subject served in one step.
type Flow struct {
	At               time.Time
	Requests, Errors int64
}

// Flows reads every subject's requests since from in steps, oldest first.
// Steps nothing was measured in are missing.
func (d *DB) Flows(ctx context.Context, from time.Time, step time.Duration) (map[string][]Flow, error) {
	rows, err := d.pool.Query(ctx, `select subject, date_bin(make_interval(secs => $2), at, 'epoch') as step, sum(requests)::bigint, sum(errors)::bigint
		from metrics_minute where at >= $1 group by 1, 2 order by 1, 2`, from, step.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Flow{}
	for rows.Next() {
		var s string
		var f Flow
		if err := rows.Scan(&s, &f.At, &f.Requests, &f.Errors); err != nil {
			return nil, err
		}
		out[s] = append(out[s], f)
	}
	return out, rows.Err()
}
