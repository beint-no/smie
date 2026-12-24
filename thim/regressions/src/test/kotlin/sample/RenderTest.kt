package sample

import no.beint.thim.FieldError
import no.beint.thim.FormErrors
import no.beint.thim.SafeHtml
import no.beint.thim.TemplateRenderer
import java.util.Locale
import kotlin.test.Test
import kotlin.test.assertContains
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

/** The module compiles strict Kotlin models with every Java warning as an error. */
class RenderTest {
    private val renderer = TemplateRenderer.fromServiceLoader()

    @Test
    fun `generic, nullable, boolean and form values render`() {
        val feature = FeaturePage(
            showIntro = true,
            hideBanner = false,
            items = listOf(Item("One", true), Item("Skipped", false), Item("Two", true)),
            itemBox = Box(Item("BoxedItem", true)),
            labelBox = Box("IntroText"),
            richHtml = SafeHtml("<b>Bold</b>"),
            emptyHtml = null,
            is2faEnabled = true,
            isActive = true,
            isPending = false,
            isLabel = "open",
            island = true,
            form = FormInput("ada@example.com"),
            fieldProps = FieldProps("Email"),
            errors = FormErrors(listOf(FieldError("email", "Invalid email", "bad@"))),
        )
        val featureHtml = renderer.renderToString(feature, Locale.ENGLISH)
        assertContains(featureHtml, "href=\"/search?mode=all&amp;q=IntroText#top%20results\"")
        assertContains(featureHtml, "href=\"/search?pending=false&amp;q=a%20b#results\"")
        val withoutPending = renderer.renderToString(feature.copy(isPending = null), Locale.ENGLISH)
        assertContains(withoutPending, "href=\"/search?q=a%20b#results\"")
        assertContains(featureHtml, "<p class=\"banner\">IntroText</p>")
        assertContains(featureHtml, "<p class=\"banner\">BoxedItem</p>")
        assertContains(featureHtml, "<li class=\"row\">One</li>")
        assertFalse("Skipped" in featureHtml, featureHtml)
        assertContains(featureHtml, "<li class=\"row\">Two</li>")
        assertContains(featureHtml, "<div class=\"rich\"><b>Bold</b></div>")
        assertContains(featureHtml, "<div class=\"empty\"></div>")
        assertContains(featureHtml, "data-role=\"admin panel\"")
        assertContains(featureHtml, "<span>2fa</span>")
        assertContains(featureHtml, "<span>active</span>")
        assertContains(featureHtml, "<span>false</span>")
        assertContains(featureHtml, "<span>open</span>")
        assertContains(featureHtml, "<span>island</span>")
        assertContains(featureHtml, "value=\"bad@\"")
        assertContains(featureHtml, "<span class=\"error\">Invalid email</span>")
    }

    @Test
    fun `a large template is split into methods that keep generic types`() {
        val largeHtml = renderer.renderToString(
            LargeGenericPage(listOf(Box(Item("Alpha", true)), Box(Item("Beta", false)))),
            Locale.ENGLISH,
        )
        assertEquals(320, largeHtml.split("<span>Alpha</span>").size - 1)
        assertEquals(320, largeHtml.split("<span>Beta</span>").size - 1)
        val part = Class.forName("sample.generated.ThimTemplatesPart${Math.floorMod("sample.LargeGenericPage".hashCode(), 32)}")
        val methods = (listOf(part) + part.declaredClasses).flatMap { it.declaredMethods.toList() }.filter { it.name.startsWith("renderPart") }
        assertTrue(methods.isNotEmpty())
        assertTrue(methods.any { "sample.Box<sample.Item>" in it.toGenericString() }, methods.joinToString { it.toGenericString() })
        assertFalse(methods.any { m -> m.parameterTypes.any { it == Any::class.java } }, methods.joinToString { it.toGenericString() })
    }
}
