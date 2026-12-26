package no.beint.thim.compiler

import kotlin.test.Test
import kotlin.test.assertContains
import kotlin.test.assertFalse

class RouteGeneratorTest {
    @Test
    fun `multiple wildcard segments generate distinct parameter names`() {
        val routes = RouteCatalog.parseExternalRoutes(
            listOf(
                "thim-external-routes\t1",
                "route\tGET\t/a/*/b/*\t\t",
                "route\tGET\t/files/{tail}/**\ttail=kotlin.String\t",
            ),
        )
        val generated = RouteGenerator(RouteCatalog(routes, emptyList())).generate("example", "AppRoutes")

        assertContains(generated, "`segment`: kotlin.String,")
        assertContains(generated, "`segment_`: kotlin.String,")
        assertContains(generated, "url.append('/').append(UrlEncoding.pathSegment(`segment`))")
        assertContains(generated, "url.append('/').append(UrlEncoding.pathSegment(`segment_`))")
        assertFalse(generated.contains("`segment_`: kotlin.String,\n        `segment_`: kotlin.String,"), generated)

        assertContains(generated, "`tail`: kotlin.String,")
        assertContains(generated, "`tail_`: kotlin.collections.List<kotlin.String>,")
        assertContains(generated, "url.append('/').append(UrlEncoding.pathSegment(`tail`))")
        assertContains(generated, "`tail_`.forEach { url.append('/').append(UrlEncoding.pathSegment(it)) }")
    }
}
