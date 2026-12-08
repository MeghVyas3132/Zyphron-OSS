-- Further networks a service joins (a service moved in from Compose keeps its
-- project's network, so the names it used still resolve).
alter table services add column networks jsonb not null default '[]';
