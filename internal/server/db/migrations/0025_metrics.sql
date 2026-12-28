-- What the host, each service and each other container used and served: a row a
-- minute for a week, a row an hour for a year.
create table metrics_minute (
  at timestamptz not null,
  subject text not null,
  cpu real not null default 0,
  cpu_max real not null default 0,
  throttled real not null default 0,
  mem bigint not null default 0,
  mem_max bigint not null default 0,
  mem_limit bigint not null default 0,
  net_rx bigint not null default 0,
  net_tx bigint not null default 0,
  disk_read bigint not null default 0,
  disk_write bigint not null default 0,
  copies integer not null default 0,
  restarts integer not null default 0,
  oom integer not null default 0,
  requests bigint not null default 0,
  errors bigint not null default 0,
  latency bigint[],
  disk_used bigint not null default 0,
  disk_total bigint not null default 0,
  pressure real not null default 0,
  primary key (subject, at)
);
create index metrics_minute_at on metrics_minute using brin (at);
create table metrics_hour (like metrics_minute including all);
