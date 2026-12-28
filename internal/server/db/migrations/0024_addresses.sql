-- The label a project answers at under the base domain; null for its name.
alter table projects add column subdomain text unique
    check (subdomain ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$');
-- The build finds the port the app listens on and sets it, once.
alter table services add column port_auto boolean not null default false;
