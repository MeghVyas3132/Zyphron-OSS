-- The share of requests, in percent, a service promises to answer; 0: none set.
alter table services add column slo double precision not null default 0 check (slo = 0 or slo between 90 and 99.99);
