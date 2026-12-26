-- 旧任务默认继续使用 WebDAV;S3/R2 配置独立保存。
ALTER TABLE backup_jobs ADD COLUMN storage_type TEXT NOT NULL DEFAULT 'webdav';
ALTER TABLE backup_jobs ADD COLUMN s3_config_json TEXT NOT NULL DEFAULT '{}';
