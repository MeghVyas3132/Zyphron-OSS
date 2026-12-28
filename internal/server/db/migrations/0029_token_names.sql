-- contract: none needed (the previous server leaves both columns at their
-- defaults).
-- Tokens can be told apart: what each is for, and when it was last used.
alter table tokens add column name text not null default '';
alter table tokens add column last_used_at timestamptz;
