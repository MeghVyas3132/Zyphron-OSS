-- Credentials sealed with the master key (internal/secret); never plaintext.
create table secrets (
    name       text primary key,
    sealed     bytea not null,
    updated_at timestamptz not null default now()
);
