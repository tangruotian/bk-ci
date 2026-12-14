USE devops_ci_environment;
SET NAMES utf8mb4;

DROP PROCEDURE IF EXISTS ci_environment_schema_update;

DELIMITER <CI_UBF>

CREATE PROCEDURE ci_environment_schema_update()
BEGIN

    DECLARE db VARCHAR(100);
    SET AUTOCOMMIT = 0;
    SELECT DATABASE() INTO db;

    IF NOT EXISTS(SELECT 1
                   FROM information_schema.COLUMNS
                   WHERE TABLE_SCHEMA = db
                     AND TABLE_NAME = 'T_ENVIRONMENT_SLAVE_GATEWAY'
                     AND COLUMN_NAME = 'COLLECTOR_MANIFEST_URL') THEN
    ALTER TABLE `T_ENVIRONMENT_SLAVE_GATEWAY`
            ADD COLUMN `COLLECTOR_MANIFEST_URL` varchar(1024) DEFAULT NULL COMMENT '采集器升级清单地址';
    END IF;

    IF NOT EXISTS(SELECT 1
                   FROM information_schema.COLUMNS
                   WHERE TABLE_SCHEMA = db
                     AND TABLE_NAME = 'T_ENVIRONMENT_THIRDPARTY_AGENT'
                     AND COLUMN_NAME = 'TRANSPORT_MODE') THEN
    ALTER TABLE `T_ENVIRONMENT_THIRDPARTY_AGENT`
            ADD COLUMN `TRANSPORT_MODE` varchar(16) NOT NULL DEFAULT 'HTTP_V1' COMMENT '传输模式(HTTP_V1/WS_V2)';
    END IF;

    IF NOT EXISTS(SELECT 1
                   FROM information_schema.STATISTICS
                   WHERE TABLE_SCHEMA = db
                     AND TABLE_NAME = 'T_ENVIRONMENT_THIRDPARTY_AGENT'
                     AND INDEX_NAME = 'idx_transport_status') THEN
    ALTER TABLE `T_ENVIRONMENT_THIRDPARTY_AGENT`
            ADD INDEX `idx_transport_status` (`TRANSPORT_MODE`, `STATUS`);
    END IF;

    COMMIT;
END <CI_UBF>
DELIMITER ;
COMMIT;
CALL ci_environment_schema_update();
