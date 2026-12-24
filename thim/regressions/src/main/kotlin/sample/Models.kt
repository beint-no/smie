package sample

import no.beint.thim.FormErrors
import no.beint.thim.SafeHtml

data class Box<T>(val value: T)

data class Item(val name: String, val active: Boolean)

data class FormInput(val email: String)

data class FieldProps(val label: String)

data class FeaturePage(
    val showIntro: Boolean,
    val hideBanner: Boolean,
    val items: List<Item>,
    val itemBox: Box<Item>,
    val labelBox: Box<String>,
    val richHtml: SafeHtml?,
    val emptyHtml: SafeHtml?,
    val is2faEnabled: Boolean,
    val isActive: Boolean,
    val isPending: Boolean?,
    val isLabel: String,
    val island: Boolean,
    val form: FormInput,
    val fieldProps: FieldProps,
    val errors: FormErrors,
) {
    private val unusedPrivate: String = "hidden"
}

data class LargeGenericPage(
    val boxes: List<Box<Item>>,
)
