-- The service that answers at the project's own address (see compile's barer).
-- It was the first by age with a port and a release, so an older service took
-- the address over with its first deploy.
alter table projects add column main_service bigint references services (id) on delete set null;
update projects p set main_service = (select s.id from services s where s.project_id = p.id and s.port > 0 and s.preview_pr is null
    and exists (select 1 from releases r where r.service_id = s.id and r.status in ('promoted', 'releasing')) order by s.id limit 1);
