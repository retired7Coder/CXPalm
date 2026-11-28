package dev.cxpalm

import com.journeyapps.barcodescanner.CaptureActivity
import com.journeyapps.barcodescanner.ScanOptions
import java.net.URI

class ComputerScannerActivity : CaptureActivity()

internal class ComputerQR(val origin: String, val ticket: String) {
    override fun toString() = "ComputerQR(origin=$origin, ticket=<redacted>)"
}

// 只识别本应用的一次性配对片段，不打开链接，也不把凭据放入 HTTP 地址。
internal fun scannedComputer(value: String): ComputerQR {
    require(value.length in 1..2048 && value.none { it.isISOControl() }) {
        "这不是有效的免密配对码，请在电脑更新 CXPalm 并重新生成二维码。"
    }
    val uri=URI(value)
    require(uri.path=="/cxpalm/" && uri.rawFragment?.matches(Regex("cxpalm-pair=[0-9a-f]{64}"))==true)
    return ComputerQR(loginOrigin(value.substringBefore('#')),uri.rawFragment!!.removePrefix("cxpalm-pair="))
}

internal fun computerScanOptions(prompt: String): ScanOptions = ScanOptions()
    .setDesiredBarcodeFormats(ScanOptions.QR_CODE)
    .setCaptureActivity(ComputerScannerActivity::class.java)
    .setOrientationLocked(false)
    .setBeepEnabled(false)
    .setBarcodeImageEnabled(false)
    .setPrompt(prompt)
