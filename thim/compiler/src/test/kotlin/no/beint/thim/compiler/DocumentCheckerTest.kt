package no.beint.thim.compiler

import kotlin.test.Test
import kotlin.test.assertTrue

class DocumentCheckerTest {
    @Test
    fun `nested forms are rejected`() {
        val problems = check(
            """
            <html><body>
            <form action="/a">
              <form action="/b"></form>
            </form>
            </body></html>
            """.trimIndent(),
        )

        assertTrue(problems.any { it.contains("THIM-FORM-NESTED") }, problems.toString())
    }

    @Test
    fun `sibling forms are allowed`() {
        val problems = check(
            """
            <html><body>
            <form action="/a"></form>
            <form action="/b"></form>
            </body></html>
            """.trimIndent(),
        )

        assertTrue(problems.none { it.contains("THIM-FORM-NESTED") }, problems.toString())
    }

    @Test
    fun `label for must match an id`() {
        val problems = check(
            """
            <html><body>
            <label for="missing">Name</label>
            </body></html>
            """.trimIndent(),
        )

        assertTrue(problems.any { it.contains("THIM-REFERENCE-UNKNOWN") && it.contains("for=") }, problems.toString())
    }

    @Test
    fun `th field with inner whitespace matches label for and detects duplicate ids`() {
        val valid = check(
            """
            <html><body>
            <form th:object="${'$'}{form}">
              <label for="email">Email</label>
              <input th:field="*{ email }">
            </form>
            </body></html>
            """.trimIndent(),
        )
        assertTrue(valid.isEmpty(), valid.toString())

        val duplicate = check(
            """
            <html><body>
            <div id="email"></div>
            <form th:object="${'$'}{form}">
              <input th:field="*{ email }">
            </form>
            </body></html>
            """.trimIndent(),
        )
        assertTrue(duplicate.any { it.contains("THIM-ID-DUPLICATE") }, duplicate.toString())
    }

    private fun check(source: String): List<String> {
        val checker = DocumentChecker {}
        checker.check(TemplateParser("page", source).parse())
        return checker.problems
    }
}
