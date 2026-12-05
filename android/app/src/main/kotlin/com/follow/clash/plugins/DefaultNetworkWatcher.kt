package com.follow.clash.plugins

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Handler
import android.os.Looper
import android.telephony.TelephonyManager
import com.follow.clash.common.GlobalState

// `activeNetwork` can name the previous default for seconds after the callbacks moved on.
class DefaultNetworkWatcher(
    private val connectivity: ConnectivityManager,
    private val context: Context,
    private val onChanged: (Map<String, Any?>) -> Unit,
) {
    private val handler = Handler(Looper.getMainLooper())
    private val report = Runnable { onChanged(state()) }
    private var registered = false

    @Volatile
    private var current: Pair<Network, NetworkCapabilities>? = null

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) = schedule()

        override fun onCapabilitiesChanged(network: Network, capabilities: NetworkCapabilities) {
            current = network to capabilities
            schedule()
        }

        override fun onLost(network: Network) {
            if (current?.first == network) current = null
            schedule()
        }
    }

    fun start() {
        if (registered) return
        current = connectivity.activeNetwork?.let { network ->
            connectivity.getNetworkCapabilities(network)?.let { network to it }
        }
        runCatching { connectivity.registerDefaultNetworkCallback(callback) }
            .onSuccess { registered = true }
            .onFailure { error -> GlobalState.log("Unable to watch the default network: $error") }
        handler.post(report)
    }

    fun stop() {
        handler.removeCallbacks(report)
        if (!registered) return
        runCatching { connectivity.unregisterNetworkCallback(callback) }
        registered = false
    }

    private fun schedule() {
        handler.removeCallbacks(report)
        handler.postDelayed(report, SETTLE_MILLIS)
    }

    // The Core has a network-aware group that needs the transport and, on
    // cellular, the operator: an interface name says "rmnet0", never "China
    // Telecom". `kind` is what the Core matches first; `carrier` is only
    // meaningful on cellular and is left null elsewhere, because a phone on
    // Wi-Fi still knows its SIM operator and reporting it would be a lie.
    private fun state(): Map<String, Any?> {
        val capabilities = current?.second
        fun has(transport: Int) = capabilities?.hasTransport(transport) == true

        val wifi = has(NetworkCapabilities.TRANSPORT_WIFI) ||
            has(NetworkCapabilities.TRANSPORT_WIFI_AWARE)
        val ethernet = has(NetworkCapabilities.TRANSPORT_ETHERNET)
        val cellular = has(NetworkCapabilities.TRANSPORT_CELLULAR)
        val kind = when {
            wifi -> "wifi"
            ethernet -> "ethernet"
            cellular -> "cellular"
            else -> null // VPN 或未知：交给 Core 自己按默认路由判断
        }

        return mapOf(
            "wifi" to wifi,
            "vpn" to has(NetworkCapabilities.TRANSPORT_VPN),
            "kind" to kind,
            "carrier" to if (cellular) carrier() else null,
        )
    }

    // MCC+MNC first: it survives a localised operator name. getNetworkOperator()
    // needs no permission, unlike the *Name() variants on newer Androids.
    private fun carrier(): String? {
        val telephony = runCatching {
            context.getSystemService(TelephonyManager::class.java)
        }.getOrNull()

        val operator = runCatching { telephony?.networkOperator }.getOrNull().orEmpty()
        if (operator.length >= 5 && operator.startsWith("460")) {
            when (operator.substring(3)) {
                "03", "05", "11" -> return "telecom"   // 中国电信
                "01", "06", "09" -> return "unicom"    // 中国联通
                "00", "02", "04", "07", "08" -> return "cmcc" // 中国移动
                "15" -> return "broadnet"              // 中国广电
            }
        }

        val name = runCatching { telephony?.networkOperatorName }
            .getOrNull().orEmpty().uppercase()
        return when {
            name.contains("TELECOM") || name.contains("电信") -> "telecom"
            name.contains("UNICOM") || name.contains("联通") -> "unicom"
            name.contains("MOBILE") || name.contains("移动") -> "cmcc"
            name.contains("BROADNET") || name.contains("广电") -> "broadnet"
            else -> null
        }
    }
}

private const val SETTLE_MILLIS = 500L
