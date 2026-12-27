-- The dashboard's login (phase 1d): one owner, passkeys only. A passkey is
-- added through a one-time link printed on the server, or from a session.
create table passkeys (
    id           bytea primary key,
    name         text not null,
    credential   jsonb not null,
    created_at   timestamptz not null default now(),
    last_used_at timestamptz
);

create table sessions (
    hash       bytea primary key, -- SHA-256 of the cookie
    passkey    bytea not null references passkeys (id) on delete cascade,
    created_at timestamptz not null default now(),
    seen_at    timestamptz not null default now()
);

create table passkey_links (
    hash       bytea primary key, -- SHA-256 of the link's token
    expires_at timestamptz not null
);
