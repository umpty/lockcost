SET NAMES utf8mb4;
SET SESSION TRANSACTION READ ONLY;
SET SESSION lock_wait_timeout = 2;
/*!80000 SET SESSION information_schema_stats_expiry = 0 */;

SELECT JSON_OBJECT('lockcost', 1, 'version', VERSION(), 'build', @@version_comment, 'schema', DATABASE());

SET @variables = IF(VERSION() LIKE '%MariaDB%', 'information_schema', 'performance_schema');
SET @question = CONCAT('SELECT JSON_OBJECT(''variable'', LOWER(variable_name), ''value'', variable_value) FROM ', @variables, '.global_variables
  WHERE LOWER(variable_name) IN (''alter_algorithm'', ''aurora_version'', ''character_set_server'', ''collation_server'', ''explicit_defaults_for_timestamp'',
  ''foreign_key_checks'', ''innodb_autoinc_lock_mode'', ''innodb_buffer_pool_size'', ''innodb_default_row_format'',
  ''innodb_file_per_table'', ''innodb_instant_alter_column_allowed'', ''innodb_lock_wait_timeout'', ''innodb_online_alter_log_max_size'', ''innodb_page_size'',
  ''innodb_sort_buffer_size'', ''innodb_stats_on_metadata'', ''innodb_strict_mode'', ''log_bin'', ''lower_case_table_names'',
  ''old_alter_table'', ''old_mode'', ''sql_mode'', ''transaction_isolation'', ''tx_isolation'', ''wsrep_on'')');
PREPARE question FROM @question;
EXECUTE question;

SELECT JSON_OBJECT('table', table_name, 'type', table_type, 'engine', engine, 'format', row_format,
  'rows', table_rows, 'data', data_length, 'indexes', index_length, 'free', data_free)
  FROM information_schema.tables
  WHERE table_schema = DATABASE() AND @@GLOBAL.innodb_stats_on_metadata = 0;

SELECT JSON_OBJECT('stored', table_name, 'columns', COUNT(*))
  FROM information_schema.columns
  WHERE table_schema = DATABASE() AND extra NOT LIKE '%VIRTUAL GENERATED%' GROUP BY table_name;

SELECT IF(COUNT(*) = 0, 'innodb_sys_tables', 'innodb_tables') INTO @inside
  FROM information_schema.tables WHERE table_schema = 'information_schema' AND table_name = 'INNODB_TABLES';
SELECT IF(COUNT(*) = 0, '0', 'total_row_versions') INTO @versions
  FROM information_schema.columns
  WHERE table_schema = 'information_schema' AND table_name = 'INNODB_TABLES' AND column_name = 'TOTAL_ROW_VERSIONS';
SET @question = CONCAT('SELECT JSON_OBJECT(''inside'', name, ''columns'', n_cols, ''versions'', ', @versions, ')
  FROM information_schema.', @inside, '
  WHERE DATABASE() NOT REGEXP ''^[A-Za-z0-9_]+$'' OR LEFT(name, CHAR_LENGTH(DATABASE()) + 1) = CONCAT(DATABASE(), ''/'')');
PREPARE question FROM @question;
EXECUTE question;
DEALLOCATE PREPARE question;

SET @question = CONCAT('SELECT JSON_OBJECT(''space'', name, ''size'', file_size)
  FROM information_schema.', IF(@inside = 'innodb_tables', 'innodb_tablespaces', 'innodb_sys_tablespaces'), '
  WHERE DATABASE() NOT REGEXP ''^[A-Za-z0-9_]+$'' OR LEFT(name, CHAR_LENGTH(DATABASE()) + 1) = CONCAT(DATABASE(), ''/'')');
PREPARE question FROM @question;
EXECUTE question;
DEALLOCATE PREPARE question;

SELECT JSON_OBJECT('transactions', COUNT(*), 'oldest', COALESCE(MAX(TIMESTAMPDIFF(SECOND, trx_started, NOW())), 0))
  FROM information_schema.innodb_trx;
SELECT JSON_OBJECT('replicas', COUNT(*)) FROM information_schema.processlist WHERE command LIKE 'Binlog Dump%';
SELECT JSON_OBJECT('end', 1);
