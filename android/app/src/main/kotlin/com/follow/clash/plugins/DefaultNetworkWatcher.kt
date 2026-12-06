package com.follow.clash.plugins

import android.content.Context
import android.content.SharedPreferences
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.telephony.ServiceState
import android.telephony.SubscriptionManager
import android.telephony.TelephonyCallback
import android.telephony.TelephonyManager
import com.follow.clash.common.GlobalState

// Reports the network the device is actually on, for the Core's network-aware group.
//
// The default-network callback is not enough: FlClash runs as a VPN, so the default
// network is its own TUN, which has no wifi/cellular transport and therefore no
// carrier either. Watching every INTERNET-capable network instead means the
// underlying Wi-Fi or cellular stays visible while the tunnel is up.
//
// The carrier is a SIM property, and only Android knows it. The core sees an
// interface called ccmni3 and nothing else, so everything it can say on its own is
// "cellular". MCC+MNC is therefore read here, from three sources in order of
// trust, and pushed through network.set.
class DefaultNetworkWatcher(
    private val connectivity: ConnectivityManager,
    private val context: Context,
    private val onChanged: (Map<String, Any?>) -> Unit,
) {
    private val handler = Handler(Looper.getMainLooper())
    private val report = Runnable { onChanged(state()) }
    private var registered = false

    // Guarded by the main looper: every callback is delivered there.
    private val networks = LinkedHashMap<Network, NetworkCapabilities>()

    private val request = NetworkRequest.Builder()
        .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
        .build()

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
            networks[network] = capabilities
            schedule()
        }

        override fun onLost(network: Network) {
            networks.remove(network)
            schedule()
        }
    }

    private var serviceCallback: Any? = null

    fun start() {
        if (registered) return
        snapshot()
        runCatching { connectivity.registerNetworkCallback(request, callback) }
            .onSuccess { registered = true }
            .onFailure { error -> GlobalState.log("Unable to watch networks: $error") }
        startTelephony()
        handler.post(report)
    }

    fun stop() {
        handler.removeCallbacks(report)
        networks.clear()
        stopTelephony()
        if (!registered) return
        runCatching { connectivity.unregisterNetworkCallback(callback) }
        registered = false
    }

    // Networks that were already up when we registered never get a callback.
    private fun snapshot() {
        runCatching {
            connectivity.allNetworks.forEach { network ->
                connectivity.getNetworkCapabilities(network)?.let { networks[network] = it }
            }
        }.onFailure { error -> GlobalState.log("Unable to read the current networks: $error") }
    }

    private fun schedule() {
        handler.removeCallbacks(report)
        handler.postDelayed(report, SETTLE_MILLIS)
    }

    // Wi-Fi wins over ethernet wins over cellular, matching what the OS itself
    // prefers when several are up; VPN transports are ignored because they say
    // nothing about the link underneath.
    private fun state(): Map<String, Any?> {
        val usable = networks.values.filter {
            it.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
        }

        fun has(transport: Int) = usable.any { it.hasTransport(transport) }

        val wifi = has(NetworkCapabilities.TRANSPORT_WIFI) ||
            has(NetworkCapabilities.TRANSPORT_WIFI_AWARE)
        val ethernet = has(NetworkCapabilities.TRANSPORT_ETHERNET)
        val cellular = has(NetworkCapabilities.TRANSPORT_CELLULAR)

        val kind = when {
            wifi -> "wifi"
            ethernet -> "ethernet"
            cellular -> "cellular"
            else -> null // 只有 VPN 或判断不出来：交给 Core 自己按默认路由判断
        }

        return mapOf(
            "wifi" to wifi,
            "vpn" to networks.values.any { it.hasTransport(NetworkCapabilities.TRANSPORT_VPN) },
            "kind" to kind,
            // 运营商只在蜂窝上有意义：在 Wi-Fi 上报 SIM 运营商是撒谎
            "carrier" to if (kind == "cellular") carrier() else null,
        )
    }

    // MCC+MNC 是唯一权威来源，且不需要 READ_PHONE_STATE。三源按可信度读：
    //   ① createForSubscriptionId(subId).networkOperator —— 当前注册网络（漫游时是访问网）
    //   ② createForSubscriptionId(subId).simOperator     —— SIM 卡本身，没注册时也有值
    //   ③ telephonyManager.networkOperator               —— 默认数据卡，双卡时可能不是这张
    // 蜂窝刚 up 的头一两秒 ① 常常是空串，② 一定有值；两个都读才不会漏。
    private fun carrier(): String? {
        val telephony = telephony ?: return null
        val subId = cellularSubId()

        val perSub = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N && subId >= 0) {
            runCatching { telephony.createForSubscriptionId(subId) }.getOrNull()
        } else null

        val candidates = listOfNotNull(
            perSub?.let { runCatching { it.networkOperator }.getOrNull() },
            perSub?.let { runCatching { it.simOperator }.getOrNull() },
            runCatching { telephony.networkOperator }.getOrNull(),
            runCatching { telephony.simOperator }.getOrNull(),
        )

        for (raw in candidates) {
            val normalized = normalizeMccMnc(raw)
            if (normalized != null) {
                // 记下来：下次蜂窝刚起、三源全空时先拿它顶上，别让内核退回 cellular
                prefs?.edit()?.putString(LAST_CARRIER, normalized)?.apply()
                return normalized
            }
        }

        // ④ 本地缓存：ROM 屏蔽了 networkOperator/simOperator 时的最后一招
        val cached = prefs?.getString(LAST_CARRIER, null)
        if (cached != null) {
            GlobalState.log("carrier unknown, using last known: $cached")
        }
        return cached
    }

    private fun normalizeMccMnc(raw: String?): String? {
        val op = raw.orEmpty().trim()
        // 460 是中国；长度不足 5 或不是 460 开头都当没读到
        if (op.length < 5 || !op.startsWith("460")) return null
        return when (op.substring(3).padStart(2, '0')) {
            "03", "05", "11" -> "telecom"                 // 中国电信
            "01", "06", "09" -> "unicom"                  // 中国联通
            "00", "02", "04", "07", "08" -> "cmcc"        // 中国移动
            "15" -> "broadnet"                            // 中国广电
            else -> null
        }
    }

    // 当前跑流量的那张蜂窝卡的 subId（双卡时差一位就会读成另一张卡的运营商）。
    // API 30+ 直接读 NetworkCapabilities#subscriptionIds；低版本退化成第一张活跃 SIM。
    // 读 MCC+MNC 与 subscriptionIds 都不需要 READ_PHONE_STATE。
    private fun cellularSubId(): Int {
        runCatching {
            val subMgr = context.getSystemService(SubscriptionManager::class.java)
            connectivity.allNetworks.forEach { network ->
                val caps = connectivity.getNetworkCapabilities(network) ?: return@forEach
                if (!caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)) return@forEach
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                    caps.subscriptionIds.firstOrNull()?.let { return it }
                }
                subMgr?.activeSubscriptionInfoList
                    ?.firstOrNull { it.simSlotIndex >= 0 }
                    ?.subscriptionId
                    ?.let { return it }
            }
        }
        return -1
    }

    // network.set 是同步调用内核的，改完 carrier 之后要给内核一个"立刻重新判定"的
    // 机会：onServiceStateChanged 在注册完成（STATE_IN_SERVICE）时才来，那一刻
    // networkOperator 才从空串变成 46003 —— 补的就是那一段空窗。
    private fun startTelephony() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return
        val telephony = telephony ?: return
        if (serviceCallback != null) return

        val cb = object : TelephonyCallback(), TelephonyCallback.ServiceStateListener {
            override fun onServiceStateChanged(state: ServiceState) {
                schedule() // 500ms 去抖后重新上报，与网络回调共用同一条路
            }
        }

        val subId = cellularSubId()
        val tm = if (subId >= 0) {
            runCatching { telephony.createForSubscriptionId(subId) }.getOrDefault(telephony)
        } else telephony

        runCatching {
            tm.registerTelephonyCallback(context.mainExecutor, cb)
            serviceCallback = cb
        }.onFailure { error -> GlobalState.log("Unable to watch telephony: $error") }
    }

    private fun stopTelephony() {
        val cb = serviceCallback as? TelephonyCallback ?: return
        serviceCallback = null
        runCatching {
            telephony?.unregisterTelephonyCallback(cb)
        }.onFailure { error -> GlobalState.log("Unable to stop telephony watch: $error") }
    }

    private val prefs: SharedPreferences? by lazy {
        runCatching { context.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE) }.getOrNull()
    }

    private val telephony: TelephonyManager? by lazy {
        runCatching { context.getSystemService(TelephonyManager::class.java) }.getOrNull()
    }
}

private const val SETTLE_MILLIS = 500L
private const val PREFS_NAME = "flclash_network"
private const val LAST_CARRIER = "last_carrier"
