-- qits-4933: the SBOM check keeps the qualified id ('qits-123') of a ticket it
-- files, so ticket_id becomes text. A row from before keeps its UUID:
-- qits-projects takes both in a path. The release before this one reads and
-- writes the column as a string too, so both run on it during a deployment.
alter table mt_sbom_ticket
    alter column ticket_id type varchar(64) using ticket_id::text;
