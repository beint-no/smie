package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.FIELD, ElementType.METHOD, ElementType.PARAMETER, ElementType.TYPE_USE})
public @interface ArraySchema {
    Schema schema() default @Schema;
    Schema arraySchema() default @Schema;
    int minItems() default 0;
    int maxItems() default Integer.MAX_VALUE;
}
