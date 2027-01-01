package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.ANNOTATION_TYPE})
public @interface Content {
    String mediaType() default "";
    Schema schema() default @Schema;
    Encoding[] encoding() default {};
    ExampleObject[] examples() default {};
}
