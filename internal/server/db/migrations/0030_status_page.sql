-- A page anyone may read that says how the project's services do.
alter table projects add column status_page boolean not null default false;
