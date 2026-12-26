package no.beint.riss.compiler

import no.beint.riss.model.Info
import no.beint.riss.model.ApiDocument
import no.beint.riss.model.Operation
import no.beint.riss.model.PathItem
import no.beint.riss.model.Response
import no.beint.riss.model.Schema
import java.math.BigDecimal
import java.math.BigInteger
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class AgentsApiWriterTest {
    private fun catalog(document: ApiDocument) =
        AgentsApiWriter.write(document, SharedFields(), emptyList()).decodeToString()

    @Test
    fun phoneExamplesStayStrings() {
        val document = ApiDocument.builder(Info("N", "1", null, null))
            .schema("Phone", Schema.builder().type("string").example("+4799999999").build())
            .path(
                "/n",
                PathItem(mapOf("get" to Operation.builder("n").response("204", Response.of("No content")).build())),
            )
            .build()
        val json = catalog(document)
        assertTrue(json.contains("+4799999999"))
        assertTrue(json.contains("\"+4799999999\""))
    }

    @Test
    fun stringAccountNumbersStayStrings() {
        val document = ApiDocument.builder(Info("N", "1", null, null))
            .schema("AccountNumber", Schema.builder().type("string").example("3000").build())
            .path(
                "/n",
                PathItem(mapOf("get" to Operation.builder("n").response("204", Response.of("No content")).build())),
            )
            .build()
        val json = catalog(document)
        assertTrue(json.contains("\"3000\""))
        assertFalse(json.contains("\"example\" : 3000") || json.contains("\"example\": 3000"))
    }

    @Test
    fun writesTheClosedJsonValueSetWithoutJackson() {
        val value = linkedMapOf(
            "text" to "quote \" slash \\ controls \b\u000c\n\r\t\u0001 emoji 😀",
            "numbers" to listOf(-2, 3L, BigInteger("4"), BigDecimal("5.25"), 6.5),
            "boolean" to true,
            "nothing" to null,
        )

        assertEquals(
            "{\"boolean\":true,\"nothing\":null,\"numbers\":[-2,3,4,5.25,6.5]," +
                "\"text\":\"quote \\\" slash \\\\ controls \\b\\f\\n\\r\\t\\u0001 emoji 😀\"}",
            CompactJsonWriter.write(value),
        )
        assertFailsWith<IllegalArgumentException> { CompactJsonWriter.write(Double.NaN) }
    }

    @Test
    fun writesRefMetadataAndExclusiveBoundsAndPropertyLimits() {
        val refWithMeta = Schema.ref("#/schemas/Item").toBuilder()
            .description("Primary item")
            .defaultValue("{}")
            .example("{\"id\":1}")
            .build()
        val nullableRefWithMeta = refWithMeta.nullable()
        val boundedNumber = Schema.builder()
            .type("number")
            .exclusiveMinimum(BigDecimal.ZERO)
            .exclusiveMaximum(BigDecimal("100.5"))
            .build()
        val boundedMap = Schema.builder()
            .type("object")
            .additionalProperties(Schema.builder().type("string").build())
            .minProperties(1)
            .maxProperties(5)
            .build()
        val document = ApiDocument.builder(Info("Meta", "1", null, null))
            .schema("Item", Schema.builder().type("object").build())
            .schema("RefWithMeta", refWithMeta)
            .schema("NullableRefWithMeta", nullableRefWithMeta)
            .schema("BoundedNumber", boundedNumber)
            .schema("BoundedMap", boundedMap)
            .path(
                "/n",
                PathItem(mapOf("get" to Operation.builder("n").response("204", Response.of("No content")).build())),
            )
            .build()

        val json = catalog(document)
        assertTrue(json.contains("\"RefWithMeta\":{\"${'$'}ref\":\"#/schemas/Item\",\"default\":\"{}\",\"description\":\"Primary item\",\"example\":\"{\\\"id\\\":1}\"}"))
        assertTrue(json.contains("\"NullableRefWithMeta\":{\"anyOf\":[{\"${'$'}ref\":\"#/schemas/Item\"},{\"type\":\"null\"}],\"default\":\"{}\",\"description\":\"Primary item\",\"example\":\"{\\\"id\\\":1}\"}"))
        assertTrue(json.contains("\"BoundedNumber\":{\"exclusiveMaximum\":100.5,\"exclusiveMinimum\":0,\"type\":\"number\"}"))
        assertTrue(json.contains("\"BoundedMap\":{\"additionalProperties\":{\"type\":\"string\"},\"maxProperties\":5,\"minProperties\":1,\"type\":\"object\"}"))
    }

    @Test
    fun omitsDuplicateDescriptionOnParameterSchema() {
        val paramSchema = Schema.builder().type("integer").description("Tenant id").build()
        val header = no.beint.riss.model.Parameter.header("X-Tenant-Id", paramSchema, true)
            .withDescription("Tenant id")
        val document = ApiDocument.builder(Info("Dedup", "1", null, null))
            .path(
                "/items",
                PathItem(mapOf("get" to Operation.builder("listItems").response("200", Response.of("OK")).build())),
            )
            .build()

        val json = AgentsApiWriter.write(document, SharedFields(parameters = listOf(header)), emptyList()).decodeToString()
        assertEquals(1, Regex("Tenant id").findAll(json).count())
    }

    @Test
    fun preservesUnicodeInCatalogTitles() {
        val document = ApiDocument.builder(Info("Blåbær 😀", "1", null, null))
            .path(
                "/n",
                PathItem(mapOf("get" to Operation.builder("n").response("204", Response.of("No content")).build())),
            )
            .build()

        assertTrue(catalog(document).contains("Blåbær 😀"))
    }

    @Test
    fun writesTypedEnumValuesForNumericAndBooleanSchemas() {
        val document = ApiDocument.builder(Info("Enums", "1", null, null))
            .schema("IntCode", Schema.builder().type("integer").enumValues(listOf("1", "2")).build())
            .schema("NullableIntCode", Schema.builder().type("integer").enumValues(listOf("1", "2")).build().nullable())
            .schema("Rate", Schema.builder().type("number").enumValues(listOf("0.5", "1.0")).build())
            .schema("Flag", Schema.builder().type("boolean").enumValues(listOf("true", "false")).build())
            .schema("StringCode", Schema.builder().type("string").enumValues(listOf("3000", "true")).build())
            .path(
                "/n",
                PathItem(mapOf("get" to Operation.builder("n").response("204", Response.of("No content")).build())),
            )
            .build()

        val json = catalog(document)
        assertTrue(json.contains("\"IntCode\":{\"enum\":[1,2],\"type\":\"integer\"}"))
        assertTrue(json.contains("\"NullableIntCode\":{\"enum\":[1,2,null],\"type\":[\"integer\",\"null\"]}"))
        assertTrue(json.contains("\"Rate\":{\"enum\":[0.5,1.0],\"type\":\"number\"}"))
        assertTrue(json.contains("\"Flag\":{\"enum\":[true,false],\"type\":\"boolean\"}"))
        assertTrue(json.contains("\"StringCode\":{\"enum\":[\"3000\",\"true\"],\"type\":\"string\"}"))
    }
}
