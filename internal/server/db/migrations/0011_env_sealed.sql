-- Service env (app secrets) sealed at rest with the master key. When it is
-- set, env holds '{}'. Rows written before the server had a key are sealed at
-- start (SealPlainEnv).
alter table services add column env_sealed bytea;
