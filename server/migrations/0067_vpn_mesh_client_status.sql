-- 0067: mesh 客户端状态（版本 / 最近握手 / 错误）。
ALTER TABLE `vpn_mesh_nodes`
  ADD COLUMN `client_version` VARCHAR(64) NOT NULL DEFAULT '',
  ADD COLUMN `last_handshake_at` BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN `last_error` TEXT;