-- Pull request previews (spec §7.5): a preview is a service row of its own,
-- pr<n>-<service>, so releases, events and rollback work as for any service.
-- Names starting with pr<n>- are kept for previews.
alter table services add column preview_pr int, add column preview_of text;
alter table services drop constraint services_name_check;
alter table services add constraint services_name_check check (
    (preview_pr is null and name ~ '^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$' and name !~ '^pr[0-9]+-')
    or (preview_pr is not null and name ~ '^pr[0-9]{1,9}-[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$')
);
