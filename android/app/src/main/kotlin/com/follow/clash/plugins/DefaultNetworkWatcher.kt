package com.follow.clash.plugins

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.Handler
import android.os.Looper
import android.telephony.TelephonyManager
import com.follow.clash.common.GlobalState

// Reports the network the device is actually on, for the Core's network-aware group.
//
// The default-network callback is not enough: FlClash runs as a VPN, so the default
// network is its own TUN, which has no wifi/cellular transport and therefore no
// carrier either. Watching every INTERNET-capable network instead means the
// underlying Wi-Fi or cellular stays visible while the tunnel is up.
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

    fun start() {
        if (registered) return
        snapshot()
        runCatching { connectivity.registerNetworkCallback(request, callback) }
            .onSuccess { registered = true }
            .onFailure { error -> GlobalState.log("Unable to watch networks: $error") }
        handler.post(report)
    }

    fun stop() {
        handler.removeCallbacks(report)
        networks.clear()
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

    // MCC+MNC first: it survives a localised operator name. getNetworkOperator()
    // needs no permission, unlike the type-querying APIs that want READ_PHONE_STATE.
    private fun carrier(): String? {
        val telephony = telephony ?: return null

        val operator = runCatching { telephony.networkOperator }.getOrNull().orEmpty()
        if (operator.length >= 5 && operator.startsWith("460")) {
            when (operator.substring(3)) {
                "03", "05", "11" -> return "telecom"   // 中国电信
                "01", "06", "09" -> return "unicom"    // 中国联通
                "00", "02", "04", "07", "08" -> return "cmcc" // 中国移动
                "15" -> return "broadnet"              // 中国广电
            }
        }

        val name = runCatching { telephony.networkOperatorName }
            .getOrNull().orEmpty().uppercase()
        return when {
            name.contains("TELECOM") || name.contains("电信") -> "telecom"
            name.contains("UNICOM") || name.contains("联通") -> "unicom"
            name.contains("MOBILE") || name.contains("移动") -> "cmcc"
            name.contains("BROADNET") || name.contains("广电") -> "broadnet"
            else -> null
        }
    }

    private val telephony: TelephonyManager? by lazy {
        runCatching { context.getSystemService(TelephonyManager::class.java) }.getOrNull()
    }
}

private const val SETTLE_MILLIS = 500L
