-- Custom domains: the routes table gains a verification status. Only verified
-- (and failing, during their grace) domains are routed and get certificates.
-- Rows from before verification existed start pending and are checked.
alter table routes
    add column status        text not null default 'pending' check (status in ('pending', 'verified', 'failing')),
    add column why           text not null default '',
    add column checked_at    timestamptz,
    add column failing_since timestamptz,
    add column created_at    timestamptz not null default now();

-- Phase 1c Task 5 sets it: a Cloudflare-proxied project's domains may resolve
-- to Cloudflare's addresses.
alter table projects add column cloudflare_proxied boolean not null default false;
