package com.stockmanager.app.data

import android.content.Context

/** App 本地设置：后端地址与 Bearer Token。 */
class Settings(context: Context) {
    private val prefs = context.getSharedPreferences("settings", Context.MODE_PRIVATE)

    var baseUrl: String
        get() = sanitizeBaseUrl(prefs.getString(KEY_BASE_URL, DEFAULT_BASE_URL) ?: DEFAULT_BASE_URL)
        set(value) = prefs.edit().putString(KEY_BASE_URL, sanitizeBaseUrl(value)).apply()

    /** 后端 API 的 Bearer Token，与后端 config.yaml 的 http.auth_token 一致 */
    var authToken: String
        get() = sanitizeToken(prefs.getString(KEY_AUTH_TOKEN, "") ?: "")
        set(value) = prefs.edit().putString(KEY_AUTH_TOKEN, sanitizeToken(value)).apply()

    companion object {
        private const val KEY_BASE_URL = "base_url"
        private const val KEY_AUTH_TOKEN = "auth_token"

        // 开发期模拟器访问宿主机用 10.0.2.2；真机改为后端的 Tailscale IP
        const val DEFAULT_BASE_URL = "http://10.0.2.2:8080"

        /**
         * 归一化后端地址（防御手机从 Tailscale App 直接复制裸 IP `100.x.y.z` 导致缺 `http://` 崩溃或缺 `:8080` 连不上）：
         * - 剥离首尾空白、引号与末尾多余斜杠；
         * - 若未写 `http://` / `https://`，自动补齐 `http://`；
         * - 若为 `http://` 且主机部分未显式指定端口（如直接粘贴 `100.x.y.z` 或 MagicDNS 主机名），自动补默认端口 `:8080`。
         */
        internal fun sanitizeBaseUrl(raw: String): String {
            var s = raw.trim().trim('"', '\'').trim()
            if (s.isEmpty()) return DEFAULT_BASE_URL
            if (!s.startsWith("http://", ignoreCase = true) && !s.startsWith("https://", ignoreCase = true)) {
                s = "http://$s"
            }
            // 剥离误粘的接口后缀（如 /healthz）与尾部斜杠
            s = s.removeSuffix("/").removeSuffix("/healthz").removeSuffix("/")
            val schemeEnd = s.indexOf("://")
            if (schemeEnd > 0) {
                val scheme = s.substring(0, schemeEnd).lowercase()
                val rest = s.substring(schemeEnd + 3)
                val slashIdx = rest.indexOf('/')
                val authority = if (slashIdx >= 0) rest.substring(0, slashIdx) else rest
                val path = if (slashIdx >= 0) rest.substring(slashIdx) else ""
                val hasPort = if (authority.startsWith("[")) {
                    // IPv6 形如 [fd7a:...]:8080
                    authority.contains("]:")
                } else {
                    authority.contains(':')
                }
                val normalizedAuth = if (!hasPort && scheme == "http" && authority.isNotBlank()) {
                    "$authority:8080"
                } else {
                    authority
                }
                return "$scheme://$normalizedAuth$path"
            }
            return s
        }

        /**
         * 清理粘贴时常见误带字符：首尾空白、换行、`auth_token:` 前缀、`Bearer ` 前缀、首尾引号。
         */
        internal fun sanitizeToken(raw: String): String {
            var s = raw.trim()
            if (s.startsWith("auth_token:", ignoreCase = true)) {
                s = s.substringAfter(":").trim()
            }
            if (s.startsWith("Bearer ", ignoreCase = true)) {
                s = s.substring(7).trim()
            }
            s = s.trim('"', '\'').trim()
            if (s.startsWith("Bearer ", ignoreCase = true)) {
                s = s.substring(7).trim()
            }
            return s.trim('"', '\'').trim()
        }
    }
}
