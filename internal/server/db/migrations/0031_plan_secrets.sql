-- The apps' environment in a stored plan, and an adopted container's as it was
-- found, sealed with the master key like services.env_sealed. The plan's body
-- then has none, and adopted.spec is null. What was stored in the clear is
-- sealed by the server (SealStored) once no previous server can still read it.
alter table plan_revisions add column env_sealed bytea;
alter table adopted add column spec_sealed bytea;
