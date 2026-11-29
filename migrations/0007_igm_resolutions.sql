-- ref names a complaint in our own admin URLs; context is what we need to message the complainant unprompted.
ALTER TABLE igm_issues ADD COLUMN IF NOT EXISTS ref uuid NOT NULL DEFAULT gen_random_uuid();
ALTER TABLE igm_issues ADD COLUMN IF NOT EXISTS context jsonb NOT NULL DEFAULT '{}';
ALTER TABLE igm_issues ADD COLUMN IF NOT EXISTS resolutions jsonb NOT NULL DEFAULT '[]';
CREATE UNIQUE INDEX IF NOT EXISTS idx_igm_issues_ref ON igm_issues (ref);
