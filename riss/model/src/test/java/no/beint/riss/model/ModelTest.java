package no.beint.riss.model;

import org.junit.jupiter.api.Test;

import java.math.BigDecimal;
import java.util.List;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNull;

class ModelTest {
    @Test
    void additionalPropertiesAllowedTrueClearsAdditionalPropertiesSchema() {
        var typedMap = Schema.builder()
                .type("object")
                .additionalProperties(Schema.builder().type("string").build())
                .build();

        var openMap = typedMap.toBuilder()
                .additionalPropertiesAllowed(true)
                .build();

        assertNull(openMap.additionalProperties());
        assertEquals(Boolean.TRUE, openMap.additionalPropertiesAllowed());
    }

    @Test
    void schemaAndPathItemSupportStructuralEquality() {
        var schemaA = Schema.builder()
                .type("object")
                .description("Item")
                .property("id", Schema.builder().type("integer").minimum(BigDecimal.ONE).build())
                .require("id")
                .build();
        var schemaB = Schema.builder()
                .type("object")
                .description("Item")
                .property("id", Schema.builder().type("integer").minimum(BigDecimal.ONE).build())
                .require("id")
                .build();
        var schemaC = schemaA.withDescription("Other");

        assertEquals(schemaA, schemaB);
        assertEquals(schemaA.hashCode(), schemaB.hashCode());
        assertNotEquals(schemaA, schemaC);

        assertEquals(new MediaType(Schema.ref("#/schemas/Item")), new MediaType(Schema.ref("#/schemas/Item")));
        assertEquals(
                Parameter.path("id", Schema.builder().type("string").build()),
                Parameter.path("id", Schema.builder().type("string").build())
        );

        var opA = Operation.builder("getItem")
                .parameter(Parameter.path("id", Schema.builder().type("string").build()))
                .response("200", Response.json("OK", Schema.ref("#/schemas/Item")))
                .build();
        var opB = Operation.builder("getItem")
                .parameter(Parameter.path("id", Schema.builder().type("string").build()))
                .response("200", Response.json("OK", Schema.ref("#/schemas/Item")))
                .build();
        var pathA = new PathItem(Map.of("GET", opA));
        var pathB = new PathItem(Map.of("get", opB));
        assertEquals(pathA, pathB);
        assertEquals(pathA.hashCode(), pathB.hashCode());

        var docA = ApiDocument.builder(new Info("API", "1", null, null))
                .schema("Item", schemaA)
                .path("/items/{id}", pathA)
                .build();
        var docB = ApiDocument.builder(new Info("API", "1", null, null))
                .schema("Item", schemaB)
                .path("/items/{id}", pathB)
                .build();
        assertEquals(docA, docB);
        assertEquals(docA.hashCode(), docB.hashCode());
        assertNotEquals(
                docA,
                new ApiDocument(docA.info(), List.of(), docA.paths(), Components.empty(), List.of(), List.of())
        );
    }
}
