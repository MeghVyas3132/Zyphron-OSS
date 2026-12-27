-- Header rules and redirects Caddy applies to a service's hosts.
alter table services add column http jsonb;
