package no.beint.thim.compiler

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertTrue

class ExpressionsTest {
    @Test
    fun `message arguments are named`() {
        val expression = Expressions.message(
            "#{home.title(version=\${version}, userName=\${user.name})}",
            "test",
        )

        assertEquals("home.title", expression.key)
        assertEquals(listOf("version", "userName"), expression.arguments.keys.toList())
        assertEquals(listOf("user", "name"), expression.arguments.getValue("userName").segments.map { it.name })
    }

    @Test
    fun `positional message arguments are rejected`() {
        val problem = assertFailsWith<IllegalArgumentException> {
            Expressions.message("#{home.title(\${version})}", "test")
        }

        assertTrue(problem.message.orEmpty().contains("must use name=\${property}"))
    }

    @Test
    fun `OGNL utility objects are rejected`() {
        listOf(
            "\${#locale.language}",
            "\${#lists.isEmpty(items)}",
            "\${#temporals.format(date)}",
            "\${#numbers.formatDecimal(amount)}",
            "\${#strings.toLowerCase(name)}",
        ).forEach { expression ->
            val problem = assertFailsWith<IllegalArgumentException> {
                Expressions.path(expression, "test")
            }
            assertTrue(
                problem.message.orEmpty().contains("OGNL utility objects are not supported"),
                problem.message,
            )
        }
    }

    @Test
    fun `duplicate message arguments are rejected`() {
        val problem = assertFailsWith<IllegalArgumentException> {
            Expressions.message("#{home.title(version=\${first}, version=\${second})}", "test")
        }

        assertTrue(problem.message.orEmpty().contains("duplicate message argument 'version'"))
    }

    @Test
    fun `trailing dot and safe navigation operators are rejected`() {
        for (expression in listOf("\${user.}", "\${user?.}", "\${user.address.}")) {
            assertFailsWith<IllegalArgumentException>(expression) {
                Expressions.path(expression, "test")
            }
        }
        for (expression in listOf("*{email.}", "*{email?.}")) {
            assertFailsWith<IllegalArgumentException>(expression) {
                Expressions.selection(expression, "test")
            }
        }
    }

    @Test
    fun `url literals may contain commas and braces`() {
        val sorted = Expressions.url("@{/orders(sort='createdAt,desc', page=2)}", "test")
        assertEquals("/orders", sorted.path)
        assertEquals(
            listOf(
                UrlParameter("sort", UrlLiteral("createdAt,desc")),
                UrlParameter("page", UrlLiteral("2")),
            ),
            sorted.parameters,
        )

        val braces = Expressions.url("@{/search(q='{hello}', mode='a}b')}", "test")
        assertEquals(
            listOf(
                UrlParameter("q", UrlLiteral("{hello}")),
                UrlParameter("mode", UrlLiteral("a}b")),
            ),
            braces.parameters,
        )
    }
}
