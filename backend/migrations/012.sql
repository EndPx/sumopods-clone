ALTER TABLE deployments ADD COLUMN template text NOT NULL DEFAULT '' CHECK (template IN ('', 'hermes'));
CREATE UNIQUE INDEX deployments_hermes_slot ON deployments(template)
WHERE template='hermes' AND status IN ('starting','running','stopping');
