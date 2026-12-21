-- qits-4319: an artifact's project is its UUID, never a slug. The bus stored
-- the projectId a SoftwareRelease carried verbatim, and every producer sends
-- the slug ('qits'), so a slug release and a UUID release of one package keyed
-- two SBOM tickets. The listener now resolves the UUID itself; the rows it
-- wrote before forget their slug here. The next SBOM check refills a row it
-- reports from its repository's project, and a ticket that was keyed by the
-- slug has no finding left and is closed by the check itself.
update mt_artifact
set project_id = null
where project_id is not null
  and project_id !~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';
