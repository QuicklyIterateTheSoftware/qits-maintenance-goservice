-- qits-4162: classify pre-cutover contract rows whose section was left NULL
-- during the qits-4039 HTTP backfill from legacy Java qits-maintenance
-- (the /maintenance/api/artifacts/versions DTO omitted section, losing both
-- SoftwareRelease.section = 'contracts' and Java's V15 classification).
--
-- Only rows with section IS NULL are touched: contract packages published
-- after cutover by qits-release arrive with section = 'artifacts' and a
-- generated CycloneDX 1.6 SBOM (qits-3927) and stay subject to sbom-check.
UPDATE mt_artifact
   SET section = 'contracts'
 WHERE section IS NULL
   AND (
        (LOWER(ecosystem) = 'maven' AND name LIKE 'eu.wohlben.qits:%-golden-masters')
     OR (LOWER(ecosystem) = 'maven' AND name LIKE 'eu.wohlben.qits:%-pacts-%')
     OR (LOWER(ecosystem) = 'npm'   AND name LIKE '@qits/%-golden-masters')
     OR (LOWER(ecosystem) = 'npm'   AND name LIKE '@qits/%-pacts-%')
     OR (LOWER(ecosystem) = 'go'    AND name LIKE '%-golden-masters')
     OR (LOWER(ecosystem) = 'go'    AND name LIKE '%-pacts-%')
   );
