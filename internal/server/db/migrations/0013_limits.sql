-- Limits by stack and the OOM rule's ceiling. stack is what the last
-- production build detected ('' for a Dockerfile); max_memory_mb 0 means the
-- default ceiling (compile.MaxMemory).
alter table services
    add column stack         text not null default '',
    add column max_memory_mb integer not null default 0 check (max_memory_mb >= 0);
