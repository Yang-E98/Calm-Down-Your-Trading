package com.stockmanager.app.ui.screens

import androidx.appcompat.app.AppCompatDelegate
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.FilterChip
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.text.input.VisualTransformation
import androidx.compose.ui.unit.dp
import androidx.core.os.LocaleListCompat
import com.stockmanager.app.R
import com.stockmanager.app.data.Health
import com.stockmanager.app.data.OpendState
import com.stockmanager.app.ui.theme.LossRed
import com.stockmanager.app.ui.theme.ProfitGreen

@Composable
fun SettingsScreen(
    baseUrl: String,
    authToken: String,
    authOk: Boolean?,
    health: Health?,
    opendState: OpendState?,
    onSave: (url: String, token: String) -> Unit,
) {
    var url by remember(baseUrl) { mutableStateOf(baseUrl) }
    var token by remember(authToken) { mutableStateOf(authToken) }
    var showToken by remember { mutableStateOf(false) }

    Column(
        modifier = Modifier.fillMaxWidth().padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp),
    ) {
        Text(stringResource(R.string.settings_backend), style = MaterialTheme.typography.titleMedium)
        OutlinedTextField(
            value = url,
            onValueChange = { url = it },
            label = { Text(stringResource(R.string.label_backend_url)) },
            modifier = Modifier.fillMaxWidth(),
            singleLine = true,
        )
        OutlinedTextField(
            value = token,
            onValueChange = { token = it },
            label = { Text(stringResource(R.string.label_token)) },
            modifier = Modifier.fillMaxWidth(),
            singleLine = true,
            visualTransformation = if (showToken) VisualTransformation.None else PasswordVisualTransformation(),
            trailingIcon = {
                TextButton(onClick = { showToken = !showToken }) {
                    Text(stringResource(if (showToken) R.string.btn_hide else R.string.btn_show))
                }
            },
        )
        Button(onClick = { onSave(url, token) }) { Text(stringResource(R.string.btn_save_test)) }

        Card(Modifier.fillMaxWidth()) {
            Column(Modifier.padding(16.dp), verticalArrangement = Arrangement.spacedBy(8.dp)) {
                Text(stringResource(R.string.conn_status), style = MaterialTheme.typography.titleSmall)
                StatusRow(stringResource(R.string.status_backend), health?.ok == true)
                StatusRow(stringResource(R.string.status_auth), authOk == true)
                StatusRow(stringResource(R.string.status_opend), health?.opendConnected == true)
                StatusRow(stringResource(R.string.status_qot), opendState?.qotLogined == true)
                StatusRow(stringResource(R.string.status_trd), opendState?.trdLogined == true)
            }
        }

        LanguagePicker()

        Text(
            stringResource(R.string.settings_hint),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/**
 * App 语言切换（跟随系统 / English / 中文）。
 * 使用 AppCompat per-app locale：选择会自动持久化（Manifest 中 autoStoreLocales），
 * 切换时 Activity 自动重建并应用新语言。
 */
@Composable
private fun LanguagePicker() {
    val currentTag = AppCompatDelegate.getApplicationLocales().toLanguageTags()

    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
        Text(stringResource(R.string.settings_language), style = MaterialTheme.typography.titleMedium)
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            LanguageChip(stringResource(R.string.lang_system), selected = currentTag.isEmpty(), tag = "")
            LanguageChip(stringResource(R.string.lang_english), selected = currentTag.startsWith("en"), tag = "en")
            LanguageChip(stringResource(R.string.lang_chinese), selected = currentTag.startsWith("zh"), tag = "zh")
        }
    }
}

@Composable
private fun LanguageChip(label: String, selected: Boolean, tag: String) {
    FilterChip(
        selected = selected,
        onClick = {
            AppCompatDelegate.setApplicationLocales(
                if (tag.isEmpty()) LocaleListCompat.getEmptyLocaleList()
                else LocaleListCompat.forLanguageTags(tag),
            )
        },
        label = { Text(label) },
    )
}

@Composable
private fun StatusRow(label: String, ok: Boolean) {
    Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.SpaceBetween) {
        Text(label, style = MaterialTheme.typography.bodyMedium)
        Text(
            stringResource(if (ok) R.string.status_ok else R.string.status_down),
            style = MaterialTheme.typography.bodyMedium,
            color = if (ok) ProfitGreen else LossRed,
        )
    }
}
