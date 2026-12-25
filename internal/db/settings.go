package db

import (
	"context"
	"database/sql"
	"errors"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/models"
)

const modelTestPromptColumns = "id, name, prompt, created_at, updated_at"

func scanModelTestPromptTemplate(row interface{ Scan(...any) error }) (models.ModelTestPromptTemplate, error) {
	var template models.ModelTestPromptTemplate
	err := row.Scan(&template.ID, &template.Name, &template.Prompt,
		&template.CreatedAt, &template.UpdatedAt)
	return template, err
}

func ListModelTestPromptTemplates(ctx context.Context, db *sql.DB) ([]models.ModelTestPromptTemplate, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+modelTestPromptColumns+" FROM model_test_prompt_templates ORDER BY id ASC")
	if err != nil {
		return nil, apperr.Database(err)
	}
	defer rows.Close()

	templates := []models.ModelTestPromptTemplate{}
	for rows.Next() {
		template, err := scanModelTestPromptTemplate(rows)
		if err != nil {
			return nil, apperr.Database(err)
		}
		templates = append(templates, template)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Database(err)
	}
	return templates, nil
}

func getModelTestPromptTemplate(ctx context.Context, db Queryer, id int64) (models.ModelTestPromptTemplate, error) {
	row := db.QueryRowContext(ctx,
		"SELECT "+modelTestPromptColumns+" FROM model_test_prompt_templates WHERE id = ?", id)
	return scanModelTestPromptTemplate(row)
}

// CreateModelTestPromptTemplate 插入一个模板，返回新建的那行。
//
// 回读与写入在同一个事务里，返回的就是这次插入的内容，不会是后来某次编辑的结果。
func CreateModelTestPromptTemplate(ctx context.Context, db *sql.DB, input *models.ModelTestPromptTemplateIn) (models.ModelTestPromptTemplate, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.ModelTestPromptTemplate{}, apperr.Database(err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		"INSERT INTO model_test_prompt_templates (name, prompt, created_at, updated_at) VALUES (?, ?, datetime('now'), datetime('now'))",
		trimSpace(input.Name), input.Prompt)
	if err != nil {
		return models.ModelTestPromptTemplate{}, apperr.Database(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return models.ModelTestPromptTemplate{}, apperr.Database(err)
	}
	template, err := getModelTestPromptTemplate(ctx, tx, id)
	if err != nil {
		return models.ModelTestPromptTemplate{}, apperr.Database(err)
	}
	if err := tx.Commit(); err != nil {
		return models.ModelTestPromptTemplate{}, apperr.Database(err)
	}
	return template, nil
}

func UpdateModelTestPromptTemplate(ctx context.Context, db *sql.DB, id int64, input *models.ModelTestPromptTemplateIn) (models.ModelTestPromptTemplate, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.ModelTestPromptTemplate{}, false, apperr.Database(err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx,
		"UPDATE model_test_prompt_templates SET name = ?, prompt = ?, updated_at = datetime('now') WHERE id = ?",
		trimSpace(input.Name), input.Prompt, id)
	if err != nil {
		return models.ModelTestPromptTemplate{}, false, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return models.ModelTestPromptTemplate{}, false, apperr.Database(err)
	}
	if affected == 0 {
		return models.ModelTestPromptTemplate{}, false, nil
	}
	template, err := getModelTestPromptTemplate(ctx, tx, id)
	if err != nil {
		return models.ModelTestPromptTemplate{}, false, apperr.Database(err)
	}
	if err := tx.Commit(); err != nil {
		return models.ModelTestPromptTemplate{}, false, apperr.Database(err)
	}
	return template, true, nil
}

func DeleteModelTestPromptTemplate(ctx context.Context, db *sql.DB, id int64) (bool, error) {
	return execAffectsOne(ctx, db, "DELETE FROM model_test_prompt_templates WHERE id = ?", id)
}

// LoadAdminCredential 返回唯一的管理员凭证行；这个库从没初始化过凭证时返回
// ok=false。
func LoadAdminCredential(ctx context.Context, db Queryer) (models.AdminCredential, bool, error) {
	var credential models.AdminCredential
	err := db.QueryRowContext(ctx,
		"SELECT credential_hash, credential_version FROM admin_credential WHERE id = 1").
		Scan(&credential.CredentialHash, &credential.CredentialVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return credential, false, nil
	}
	if err != nil {
		return credential, false, apperr.Database(err)
	}
	return credential, true, nil
}

// BootstrapAdminCredential 只在这个库从没有过管理员凭证时写入初始凭证。调用方
// 必须等本函数成功后，才能发布返回的快照。
func BootstrapAdminCredential(ctx context.Context, db *sql.DB, bootstrapHash string) (models.AdminCredential, error) {
	if credential, ok, err := LoadAdminCredential(ctx, db); err != nil || ok {
		return credential, err
	}

	_, err := db.ExecContext(ctx,
		"INSERT INTO admin_credential (id, credential_hash, credential_version) VALUES (1, ?, 1) ON CONFLICT(id) DO NOTHING",
		bootstrapHash)
	if err != nil {
		return models.AdminCredential{}, apperr.Database(err)
	}

	credential, ok, err := LoadAdminCredential(ctx, db)
	if err != nil {
		return models.AdminCredential{}, err
	}
	if !ok {
		return models.AdminCredential{}, apperr.Internal("admin credential was not persisted")
	}
	return credential, nil
}

// RotateAdminCredential 在唯一的那条凭证仍是 expectedVersion 时，原子地替换它。
//
// ok=false 表示比较并交换没有命中，属于预期情况，不是数据库错误。单条 UPDATE
// 语句的提交是原子的，调用期间不需要持有应用层的锁。
func RotateAdminCredential(ctx context.Context, db *sql.DB, replacementHash string, expectedVersion int64) (models.AdminCredential, bool, error) {
	var credential models.AdminCredential
	err := db.QueryRowContext(ctx,
		"UPDATE admin_credential SET credential_hash = ?, credential_version = credential_version + 1, rotated_at = datetime('now') WHERE id = 1 AND credential_version = ? RETURNING credential_hash, credential_version",
		replacementHash, expectedVersion).
		Scan(&credential.CredentialHash, &credential.CredentialVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return credential, false, nil
	}
	if err != nil {
		return credential, false, apperr.Database(err)
	}
	return credential, true, nil
}

const runtimeSettingsColumns = `log_body_keep_count, log_retention_days, log_body_max_bytes,
    max_retries, same_upstream_retry_interval_ms,
    auto_weight_failure_penalty, auto_weight_success_increment,
    auto_weight_recovery_increment, auto_weight_recovery_interval_seconds,
    proxy_enabled, proxy_url,
    default_upstream_timeout_seconds,
    image_storage_max_mb,
    dashboard_multiplier,
    revision, updated_at`

func scanRuntimeSettings(row interface{ Scan(...any) error }) (models.RuntimeSettings, error) {
	var settings models.RuntimeSettings
	err := row.Scan(&settings.LogBodyKeepCount, &settings.LogRetentionDays,
		&settings.LogBodyMaxBytes, &settings.MaxRetries,
		&settings.SameUpstreamRetryIntervalMs, &settings.AutoWeightFailurePenalty,
		&settings.AutoWeightSuccessIncrement, &settings.AutoWeightRecoveryIncrement,
		&settings.AutoWeightRecoveryIntervalSeconds,
		&settings.ProxyEnabled, &settings.ProxyURL,
		&settings.DefaultUpstreamTimeoutSeconds,
		&settings.ImageStorageMaxMB,
		&settings.DashboardMultiplier,
		&settings.Revision, &settings.UpdatedAt)
	return settings, err
}

// LoadRuntimeSettings 在唯一的那行缺失时返回 ok=false。
func LoadRuntimeSettings(ctx context.Context, db *sql.DB) (models.RuntimeSettings, bool, error) {
	row := db.QueryRowContext(ctx,
		"SELECT "+runtimeSettingsColumns+" FROM runtime_settings WHERE id = 1")
	settings, err := scanRuntimeSettings(row)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, false, nil
	}
	if err != nil {
		return settings, false, apperr.Database(err)
	}
	return settings, true, nil
}

// UpdateRuntimeSettings 按 revision 做比较并交换：控制台改的若是过时的副本就
// 拒绝，不会悄悄覆盖别人的修改。
func UpdateRuntimeSettings(ctx context.Context, db *sql.DB, input *models.RuntimeSettingsIn) (models.RuntimeSettings, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return models.RuntimeSettings{}, apperr.Database(err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `UPDATE runtime_settings
       SET log_body_keep_count = ?, log_retention_days = ?, log_body_max_bytes = ?,
           max_retries = ?, same_upstream_retry_interval_ms = ?,
           auto_weight_failure_penalty = ?, auto_weight_success_increment = ?,
           auto_weight_recovery_increment = ?, auto_weight_recovery_interval_seconds = ?,
           proxy_enabled = ?, proxy_url = ?,
           default_upstream_timeout_seconds = ?,
           image_storage_max_mb = ?,
           dashboard_multiplier = ?,
           revision = revision + 1, updated_at = datetime('now')
       WHERE id = 1 AND revision = ?`,
		input.LogBodyKeepCount, input.LogRetentionDays, input.LogBodyMaxBytes,
		input.MaxRetries, input.SameUpstreamRetryIntervalMs,
		input.AutoWeightFailurePenalty, input.AutoWeightSuccessIncrement,
		input.AutoWeightRecoveryIncrement, input.AutoWeightRecoveryIntervalSeconds,
		input.ProxyEnabled, trimSpace(input.ProxyURL),
		input.DefaultUpstreamTimeoutSeconds,
		input.ImageStorageMaxMB,
		input.DashboardMultiplier,
		input.Revision)
	if err != nil {
		return models.RuntimeSettings{}, apperr.Database(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return models.RuntimeSettings{}, apperr.Database(err)
	}
	if affected != 1 {
		return models.RuntimeSettings{}, apperr.Conflict("runtime settings revision conflict")
	}

	row := tx.QueryRowContext(ctx,
		"SELECT "+runtimeSettingsColumns+" FROM runtime_settings WHERE id = 1")
	updated, err := scanRuntimeSettings(row)
	if err != nil {
		return models.RuntimeSettings{}, apperr.Database(err)
	}
	updated.DatabaseOverride = true

	if err := tx.Commit(); err != nil {
		return models.RuntimeSettings{}, apperr.Database(err)
	}
	return updated, nil
}
