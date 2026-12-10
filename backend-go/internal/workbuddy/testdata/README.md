# WorkBuddy 计费目录快照（测试夹具）

这里是从真实上游抓取的 `/v3/config` 目录**计费字段**快照，供 `catalog_snapshot_test.go`
离线验证「免费优先」的判定规则。抓取时间：2026-12-10。

## 抓取方式

与 `fetchCatalogAt` 完全相同的请求：

| 区域 | URL | 客户端身份（UA） |
| --- | --- | --- |
| cn（国内版） | `https://copilot.tencent.com/v3/config` | `CLI/2.63.2 CodeBuddy/2.63.2` |
| wb（办公版） | `https://www.workbuddy.cn/v3/config` | `WorkBuddy/5.8.2` |
| intl（国际版） | `https://www.workbuddy.ai/v3/config` | `WorkBuddy/5.8.4 workbuddy-ai/5.8.4 CLI/2.161.0` |

额外请求头：`X-User-Id: 00000000-0000-0000-0000-000000000000`、`X-Product: SaaS`，
以及正常的 `Origin` / `Referer` / `X-Requested-With`。不需要登录凭据。

## 只保留计费相关字段

每个文件只有 `models[{id,name,credits}]` 与 `modelPromotions`（目录级促销）。
上下文长度、思考能力等无关字段没有存。

## 已知裁剪

- `catalog-intl.json` 里**删掉了** `glm-5.4`：真实目录里三个区域都提供该模型
  （都有 credits），没法用来验证「某区域没有该模型时必须判未知」。负例改由
  `priorityselect_test.go` 的单测覆盖。
- 其余条目一律原样保留，没有改过任何 credits 取值。

## 维护

上游改计费口径时（例如某区域停止下发 credits），按上表重新抓一份覆盖即可；
若判定规则也要随之调整，同步改 `catalog_snapshot_test.go` 的期望值。
