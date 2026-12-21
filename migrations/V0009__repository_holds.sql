-- qits-4318: the dependency names a repository's .config/qits/maintenance.yml
-- `hold:` declares, as a JSON array of globs (like mt_group.patterns). Written
-- by each successful scan; kept as it was by an UNREACHABLE or CONFIG_ERROR scan.
alter table mt_repository add column holds text not null default '[]';
