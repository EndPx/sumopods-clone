ALTER TABLE deployments DROP CONSTRAINT deployments_status_check;
ALTER TABLE deployments ADD CONSTRAINT deployments_status_check
    CHECK (status IN ('starting','provisioning','running','stopping','stopped','failed'));
ALTER TABLE deployments ADD COLUMN image text NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN http_port integer CHECK (http_port BETWEEN 1 AND 65535);
ALTER TABLE deployments ADD COLUMN workload_key text;
CREATE UNIQUE INDEX deployments_workload_key ON deployments(workload_key) WHERE workload_key IS NOT NULL;
CREATE UNIQUE INDEX deployments_one_active_image ON deployments(user_id)
    WHERE workload_key IS NOT NULL AND status IN ('provisioning','running');
