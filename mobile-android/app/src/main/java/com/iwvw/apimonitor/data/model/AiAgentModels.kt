package com.iwvw.apimonitor.data.model

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

@Serializable
data class AgentInstanceList(
    val success: Boolean = false,
    val data: List<AgentInstance> = emptyList(),
)

@Serializable
data class AgentInstance(
    val id: String = "",
    val label: String = "",
    @SerialName("hostName") val hostName: String = "",
    @SerialName("serverId") val serverId: String = "",
    val provider: String = "",
    @SerialName("providerLabel") val providerLabel: String = "",
    val port: Int = 0,
    val enabled: Boolean = true,
    @SerialName("desiredState") val desiredState: String = "running",
    @SerialName("hostOnline") val hostOnline: Boolean = false,
    val status: AgentInstanceStatus? = null,
    val lifecycle: AgentLifecycle? = null,
    @SerialName("gatewayUrl") val gatewayUrl: String = "",
    @SerialName("createdAt") val createdAt: String = "",
    @SerialName("updatedAt") val updatedAt: String = "",
) {
    /**
     * 是否在运行。
     *
     * 列表接口默认不带 `probe=1`，此时后端返回的 `lifecycle` 与 `status` 都是零值
     * （`managed=false`、`online=false`），直接取值会让在跑的主机全部显示「已停止」。
     * 因此没有可靠运行信息时按「未知」处理，由 UI 显示为未确定，而不是伪造成已停止。
     */
    val running: Boolean
        get() {
            lifecycle?.let { if (it.managed) return it.running }
            status?.let { if (it.online) return true }
            return false
        }

    /** 运行状态是否已知：未探测（两个来源都没有有效值）时为 false。 */
    val runningKnown: Boolean
        get() = lifecycle?.managed == true || status?.online == true

    val crashed: Boolean
        get() = lifecycle?.crashed ?: false

    /** 是否支持托管：只在 Agent 明确声明能力时为 true，未探测时不做断言。 */
    val supported: Boolean
        get() = lifecycle?.supported == true

    val displayName: String
        get() = label.ifBlank { hostName.ifBlank { id.take(8) } }

    val stateLabel: String
        get() = when {
            !hostOnline -> "主机离线"
            crashed -> "已崩溃"
            running -> "运行中"
            // 未探测不能当成「已停止」：那是没有依据的结论。
            !runningKnown -> "状态未知"
            else -> "已停止"
        }
}

@Serializable
data class AgentInstanceStatus(
    val running: Boolean = false,
    val online: Boolean = false,
    @SerialName("hostOnline") val hostOnline: Boolean = false,
    @SerialName("portListening") val portListening: Boolean = false,
    @SerialName("processRunning") val processRunning: Boolean = false,
    // 实测版本只在列表带 probe=1 或详情接口里出现；缺失表示未探测，不是「没有版本」。
    @SerialName("detectedVersion") val detectedVersion: String = "",
)

@Serializable
data class AgentLifecycle(
    val running: Boolean = false,
    val crashed: Boolean = false,
    val managed: Boolean = false,
    val supported: Boolean = true,
    @SerialName("desiredRunning") val desiredRunning: Boolean = false,
    @SerialName("portListening") val portListening: Boolean = false,
)

@Serializable
data class AgentMetricsResponse(
    val success: Boolean = false,
    val data: AgentMetrics = AgentMetrics(),
)

@Serializable
data class AgentMetrics(
    @SerialName("convergenceFailures") val convergenceFailures: Long = 0,
    @SerialName("convergenceRounds") val convergenceRounds: Long = 0,
    @SerialName("convergenceStarts") val convergenceStarts: Long = 0,
    @SerialName("convergenceStops") val convergenceStops: Long = 0,
    @SerialName("lifecycleFailures") val lifecycleFailures: Long = 0,
    @SerialName("lifecycleStarts") val lifecycleStarts: Long = 0,
    @SerialName("lifecycleStops") val lifecycleStops: Long = 0,
    @SerialName("uptimeSeconds") val uptimeSeconds: Long = 0,
    @SerialName("lastConvergenceAt") val lastConvergenceAt: Long = 0,
) {
    val uptimeLabel: String
        get() {
            val total = uptimeSeconds
            val days = total / 86400
            val hours = (total % 86400) / 3600
            val minutes = (total % 3600) / 60
            return when {
                days > 0 -> "${days}d ${hours}h"
                hours > 0 -> "${hours}h ${minutes}m"
                else -> "${minutes}m"
            }
        }
}

/** 生命周期动作。 */
enum class AgentAction(val apiValue: String, val label: String) {
    START("start", "启动"),
    STOP("stop", "停止"),
    RESTART("restart", "重启"),
}
