import { useState } from 'react';
import { Button } from '@cloudflare/kumo/components/button';
import { Dialog } from '@cloudflare/kumo/components/dialog';
import { Loader, Table } from '@cloudflare/kumo';
import { formatDateTime } from '../../modules/utils.js';
import { toast } from '../../modules/toast.js';
import { Download, RefreshCw, X } from '../../components/Icons.jsx';
import { formatTokensZh } from './utils.js';
import {
  exportGatewayKeyUsage,
  formatUsageCosts,
  formatUsageDuration,
  formatUsageNumber,
} from './gatewayKeyUsage.js';

function MetricCard({ label, value, sub, title }) {
  return (
    <div className="min-w-0 rounded-lg border border-kumo-line bg-kumo-recessed/25 px-3 py-2.5">
      <div className="text-[11px] text-kumo-subtle">{label}</div>
      <div
        className="mt-1 truncate font-mono text-sm font-semibold text-kumo-strong"
        title={title || value}
      >
        {value}
      </div>
      {sub && (
        <div className="mt-0.5 truncate text-[11px] text-kumo-subtle" title={sub}>
          {sub}
        </div>
      )}
    </div>
  );
}

function UsageBreakdownTable({ nameLabel, rows, rowName, emptyText }) {
  return (
    <div className="overflow-x-auto rounded-lg border border-kumo-line scrollbar-thin">
      <Table className="w-full min-w-[42rem] text-xs">
        <Table.Header variant="compact">
          <Table.Row>
            <Table.Head className="text-left">{nameLabel}</Table.Head>
            <Table.Head className="text-right">请求数</Table.Head>
            <Table.Head className="text-right">失败数</Table.Head>
            <Table.Head className="text-right">输入词元</Table.Head>
            <Table.Head className="text-right">输出词元</Table.Head>
            <Table.Head className="text-right">缓存词元</Table.Head>
            <Table.Head className="text-right">总词元</Table.Head>
          </Table.Row>
        </Table.Header>
        <Table.Body>
          {rows.length === 0 ? (
            <Table.Row>
              <Table.Cell colSpan={7} className="py-6 text-center text-kumo-subtle">
                {emptyText}
              </Table.Cell>
            </Table.Row>
          ) : (
            rows.map((row, index) => (
              <Table.Row key={row.month || row.model || row.endpointId || index}>
                <Table.Cell
                  className="max-w-[18rem] truncate font-medium text-kumo-strong"
                  title={rowName(row)}
                >
                  {rowName(row)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-strong">
                  {formatUsageNumber(row.requests)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-subtle">
                  {formatUsageNumber(row.errors)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-subtle">
                  {formatUsageNumber(row.promptTokens)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-subtle">
                  {formatUsageNumber(row.completionTokens)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-subtle">
                  {formatUsageNumber(row.cachedTokens)}
                </Table.Cell>
                <Table.Cell className="text-right font-mono tabular-nums text-kumo-strong">
                  {formatUsageNumber(row.totalTokens)}
                </Table.Cell>
              </Table.Row>
            ))
          )}
        </Table.Body>
      </Table>
    </div>
  );
}

export function GatewayKeyUsageDialog({ keysApi }) {
  const {
    gatewayKeyUsageTarget,
    gatewayKeyUsage,
    gatewayKeyUsageLoading,
    gatewayKeyUsageError,
    refreshGatewayKeyUsage,
    closeGatewayKeyUsage,
  } = keysApi;
  const open = !!gatewayKeyUsageTarget;
  const data = gatewayKeyUsage;
  const key = data?.key || gatewayKeyUsageTarget;
  const summary = data?.summary;
  const months = Array.isArray(data?.months) ? data.months : [];
  const models = Array.isArray(data?.models) ? data.models : [];
  const endpoints = Array.isArray(data?.endpoints) ? data.endpoints : [];
  const [exporting, setExporting] = useState('');

  const handleExport = async format => {
    if (!data || !key?.id || exporting) return;
    setExporting(format);
    try {
      await exportGatewayKeyUsage(key, format);
      toast.success(`已导出 ${format.toUpperCase()} 逐请求明细`);
    } catch (error) {
      toast.error(`导出失败：${error.message || '未知错误'}`);
    } finally {
      setExporting('');
    }
  };

  const rangeText = summary?.firstHour
    ? `${formatDateTime(summary.firstHour)} 至 ${formatDateTime(summary.lastHour || summary.firstHour)}`
    : '暂无小时统计数据';

  return (
    <Dialog.Root
      open={open}
      onOpenChange={value => {
        if (!value) closeGatewayKeyUsage();
      }}
    >
      <Dialog className="flex max-h-[min(calc(100dvh-2rem),52rem)] !w-[min(64rem,calc(100vw-2rem))] !max-w-[min(64rem,calc(100vw-2rem))] flex-col overflow-hidden !p-0">
        <div className="flex shrink-0 flex-wrap items-start justify-between gap-3 border-b border-kumo-line px-5 py-4">
          <div className="min-w-0 flex-1">
            <Dialog.Title className="text-sm font-semibold text-kumo-strong">
              Key 用量详情
            </Dialog.Title>
            <Dialog.Description className="mt-1 truncate text-xs text-kumo-subtle">
              {key?.name || '未命名密钥'}
              {data?.key?.maskedKey ? ` · ${data.key.maskedKey}` : ''}
              {data?.key ? ` · ${data.key.enabled ? '已启用' : '已停用'}` : ''}
            </Dialog.Description>
          </div>
          <div className="flex flex-wrap items-center justify-end gap-2">
            <Button
              size="sm"
              variant="outline"
              icon={<RefreshCw className="h-3.5 w-3.5" />}
              onClick={refreshGatewayKeyUsage}
              disabled={gatewayKeyUsageLoading || !gatewayKeyUsageTarget}
              loading={gatewayKeyUsageLoading && !!data}
            >
              刷新
            </Button>
            <Button
              size="sm"
              variant="outline"
              icon={<Download className="h-3.5 w-3.5" />}
              onClick={() => handleExport('csv')}
              disabled={!data || !!exporting}
              loading={exporting === 'csv'}
            >
              导出 CSV
            </Button>
            <Button
              size="sm"
              variant="outline"
              icon={<Download className="h-3.5 w-3.5" />}
              onClick={() => handleExport('json')}
              disabled={!data || !!exporting}
              loading={exporting === 'json'}
            >
              导出 JSON
            </Button>
            <Button
              shape="square"
              size="sm"
              variant="ghost"
              aria-label="关闭"
              onClick={closeGatewayKeyUsage}
              icon={<X className="h-4 w-4" />}
            />
          </div>
        </div>

        <div className="min-h-0 flex-1 overflow-y-auto px-5 py-4 scrollbar-thin">
          {gatewayKeyUsageError && !data ? (
            <div className="flex flex-col items-center justify-center gap-3 py-12 text-center">
              <p className="text-sm text-kumo-danger">加载用量详情失败：{gatewayKeyUsageError}</p>
              <Button size="sm" variant="outline" onClick={refreshGatewayKeyUsage}>
                重试
              </Button>
            </div>
          ) : gatewayKeyUsageLoading && !data ? (
            <div className="flex items-center justify-center gap-2 py-16 text-sm text-kumo-subtle">
              <Loader size={18} />
              正在加载用量详情...
            </div>
          ) : !data ? (
            <div className="py-16 text-center text-sm text-kumo-subtle">暂无用量数据</div>
          ) : (
            <>
              {gatewayKeyUsageError && (
                <div className="mb-3 rounded-md border border-kumo-danger/30 bg-kumo-danger/10 px-3 py-2 text-xs text-kumo-danger">
                  {gatewayKeyUsageError}
                </div>
              )}
              <div className="mb-3 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-kumo-subtle">
                <span>统计区间：{rangeText}</span>
                <span>创建：{formatDateTime(data.key?.createdAt)}</span>
                <span>
                  最近使用：{data.key?.lastUsed ? formatDateTime(data.key.lastUsed) : '从未使用'}
                </span>
                <span>
                  过期：{data.key?.expiresAt ? formatDateTime(data.key.expiresAt) : '永不过期'}
                </span>
              </div>

              <div className="grid grid-cols-[repeat(auto-fit,minmax(11rem,1fr))] gap-2">
                <MetricCard
                  label="请求数"
                  value={formatUsageNumber(summary?.requests)}
                  sub={`密钥计数器 ${formatUsageNumber(data.key?.requestCount)}`}
                />
                <MetricCard
                  label="累计词元"
                  value={formatTokensZh(summary?.totalTokens)}
                  sub={formatUsageNumber(summary?.totalTokens)}
                />
                <MetricCard
                  label="输入词元"
                  value={formatTokensZh(summary?.promptTokens)}
                  sub={formatUsageNumber(summary?.promptTokens)}
                />
                <MetricCard
                  label="输出词元"
                  value={formatTokensZh(summary?.completionTokens)}
                  sub={formatUsageNumber(summary?.completionTokens)}
                />
                <MetricCard
                  label="缓存命中"
                  value={formatTokensZh(summary?.cachedTokens)}
                  sub={`占输入 ${((Number(summary?.cachedRatio) || 0) * 100).toFixed(1)}%`}
                />
                <MetricCard
                  label="失败请求"
                  value={formatUsageNumber(summary?.errors)}
                  sub={`失败率 ${((Number(summary?.errorRate) || 0) * 100).toFixed(2)}%`}
                />
                <MetricCard
                  label="平均耗时"
                  value={formatUsageDuration(summary?.avgLatencyMs)}
                  sub={`首字节 ${formatUsageDuration(summary?.avgTtfbMs)}`}
                />
                <MetricCard
                  label="记录费用"
                  value={formatUsageCosts(summary?.costs)}
                  sub="按币种分别汇总"
                />
              </div>

              <section className="mt-4">
                <div className="mb-2 flex items-baseline justify-between gap-2">
                  <h3 className="text-xs font-semibold text-kumo-strong">按月统计</h3>
                  <span className="text-[11px] text-kumo-subtle">按站点时区归属月份</span>
                </div>
                <UsageBreakdownTable
                  nameLabel="月份"
                  rows={months}
                  rowName={row => row.month || '—'}
                  emptyText="暂无月度统计数据"
                />
              </section>

              <section className="mt-4">
                <div className="mb-2 flex items-baseline justify-between gap-2">
                  <h3 className="text-xs font-semibold text-kumo-strong">按模型统计</h3>
                  <span className="text-[11px] text-kumo-subtle">按累计词元降序</span>
                </div>
                <UsageBreakdownTable
                  nameLabel="模型"
                  rows={models}
                  rowName={row => row.model || '未知模型'}
                  emptyText="暂无模型统计数据"
                />
              </section>

              <section className="mt-4">
                <div className="mb-2 flex items-baseline justify-between gap-2">
                  <h3 className="text-xs font-semibold text-kumo-strong">按端点统计</h3>
                  <span className="text-[11px] text-kumo-subtle">按请求数降序</span>
                </div>
                <UsageBreakdownTable
                  nameLabel="端点"
                  rows={endpoints}
                  rowName={row => row.endpointName || row.endpointId || '未知端点'}
                  emptyText="暂无端点统计数据"
                />
              </section>
            </>
          )}
        </div>

        <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-kumo-line px-5 py-3">
          <p className="text-[11px] text-kumo-subtle">
            统计来自小时聚合表，导出为逐请求明细并附带聚合汇总与覆盖说明（均不含
            /v1/models 列表请求）；明细日志被清空时，导出中的缺失请求数会大于 0。
          </p>
          <Dialog.Close
            render={props => (
              <Button size="sm" {...props} variant="secondary">
                关闭
              </Button>
            )}
          />
        </div>
      </Dialog>
    </Dialog.Root>
  );
}
