import React, { useEffect, useState } from 'react';
import { Alert, App as AntdApp, Button, Space, Table, Tag, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { api } from '../api';
import { PageCard } from '../components';

function fmtTime(v) {
  const n = Number(v || 0);
  if (!n) return '—';
  try {
    return new Date(n).toLocaleString();
  } catch (e) {
    return '—';
  }
}

const STATE_COLORS = { up: 'green', down: 'red', pending: 'orange' };

function stateTag(value) {
  const key = String(value || '').toLowerCase();
  const color = STATE_COLORS[key] || 'default';
  return <Tag color={color}>{key || '—'}</Tag>;
}

/* 隧道状态：优先用后端字段；没有时按 mesh 状态 + 最近握手时间推导 up/down/pending */
function tunnelState(row) {
  const explicit = String((row && (row.tunnel_status || row.tunnel_state)) || '').toLowerCase();
  if (explicit) return explicit;
  const raw = String((row && row.state) || '').toLowerCase();
  if (raw === 'down') return 'down';
  // 后端尚未上报握手字段时（旧版本），先按 mesh 状态展示，避免全部误显示 pending
  const hasHandshakeField = row && (row.last_handshake_at !== undefined || row.last_handshake !== undefined);
  if (!hasHandshakeField) return 'up';
  const hs = Number((row && (row.last_handshake_at || row.last_handshake)) || 0);
  if (!hs) return 'pending';
  if (Date.now() - hs > 5 * 60 * 1000) return 'pending';
  return 'up';
}

// 组网：只读展示自建组网状态；组网设置统一在「系统设置 → 高级设置」。
export default function VpnPage() {
  const { message } = AntdApp.useApp();
  const [mesh, setMesh] = useState({ server: {}, nodes: [], total_servers: 0, joined: 0 });
  const [loading, setLoading] = useState(false);

  const load = async () => {
    setLoading(true);
    try {
      const m = await api('admin/vpn/mesh');
      setMesh(m && m.nodes ? m : { server: {}, nodes: [], total_servers: 0, joined: 0 });
    } catch (e) {
      message.error(e.message || '加载组网状态失败');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const server = mesh.server || {};
  const rows = mesh.nodes || [];
  const selfCheck = mesh.selfcheck || mesh.self_check || null;

  const columns = [
    { title: '服务器', dataIndex: 'name' },
    { title: '组网 IP', dataIndex: 'mesh_ip4', width: 140, render: (v) => v || '—' },
    { title: '组网域名', dataIndex: 'domain', width: 200, render: (v) => v || '—' },
    {
      title: '状态', dataIndex: 'state', width: 90,
      render: (v) => stateTag(v),
    },
    {
      title: '客户端版本', dataIndex: 'client_version', width: 150,
      render: (v, row) => (v || row.agent_version ? <span className="pp-mono" style={{ fontSize: 12 }}>{v || row.agent_version}</span> : '—'),
    },
    {
      title: '最近握手', dataIndex: 'last_handshake_at', width: 170,
      render: (v, row) => <span className="pp-muted">{fmtTime(v || row.last_handshake)}</span>,
    },
    {
      title: '隧道状态', width: 110,
      render: (_, row) => stateTag(tunnelState(row)),
    },
    { title: 'RTT', dataIndex: 'rtt_ms', width: 90, render: (v) => (v ? `${v} ms` : '—') },
    { title: '最近心跳', dataIndex: 'last_seen', width: 170, render: fmtTime },
    { title: 'Agent', dataIndex: 'agent_version', width: 120, render: (v) => v || '—' },
    {
      title: '最近错误', dataIndex: 'last_error', width: 220, ellipsis: true,
      render: (v) => (v
        ? <span style={{ fontSize: 12, color: 'var(--pp-danger)' }}>{v}</span>
        : <span style={{ fontSize: 12, color: 'var(--pp-text-tertiary)' }}>—</span>),
    },
  ];

  return (
    <PageCard
      title="自建组网"
      extra={(
        <Space>
          <Tag color="blue">中心 {server.mesh_domain || 'vpncenter.yzfn.top'}</Tag>
          <Tag>中心组网 IP {server.mesh_ip4 || '10.99.0.1'}</Tag>
          <Tag>网段 {server.mesh_cidr4 || '10.99.0.0/16'}</Tag>
          <Tag>已加入 {mesh.joined || 0}/{mesh.total_servers || 0}</Tag>
          <Button icon={<ReloadOutlined />} onClick={load} loading={loading}>刷新</Button>
        </Space>
      )}
    >
      <Typography.Paragraph type="secondary" style={{ marginTop: 0 }}>
        节点通过中心域名与中心服务器建立自建组网，组网内网 IP 可用于内网服务与数据同步；
        组网与 VPN 节点绑定相互独立。组网参数请在「系统设置 → 高级设置」中配置。
      </Typography.Paragraph>
      {selfCheck ? (
        <Alert
          type={selfCheck.ok === false || selfCheck.status === 'failed' ? 'warning' : 'info'}
          showIcon
          style={{ marginBottom: 12 }}
          message={`组网自检：${selfCheck.message || (selfCheck.ok === false ? '异常' : '正常')}`}
          description={selfCheck.detail || selfCheck.details || selfCheck.error || ''}
        />
      ) : null}
      <Table
        rowKey="id"
        size="small"
        pagination={{ pageSize: 12 }}
        loading={loading}
        dataSource={rows}
        columns={columns}
        scroll={{ x: 1400 }}
        locale={{ emptyText: '还没有服务器加入自建组网（等待 Agent 上报组网 IP）' }}
      />
    </PageCard>
  );
}