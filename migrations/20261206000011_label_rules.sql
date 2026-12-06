-- Label rules: a project can name GitHub labels that attach and start a workflow on their own, so an
-- issue filed by a monitoring job with the right label is picked up without the operator. Each rule
-- is {"label": "...", "workflowId": "..."}; the first rule whose label the issue carries wins.
-- Rules act only on projects with dispatch on, and only on open issues that never had a workflow.
ALTER TABLE projects ADD COLUMN label_rules jsonb NOT NULL DEFAULT '[]';

-- The label whose rule attached the ticket's current workflow; empty when the operator attached it.
-- A rule-attached ticket whose start was refused (an open dependency) is started on a later pass.
ALTER TABLE tickets ADD COLUMN attached_by_label text NOT NULL DEFAULT '';
