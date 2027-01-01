package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Repeatable;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.TYPE, ElementType.METHOD, ElementType.ANNOTATION_TYPE})
@Repeatable(ApiResponses.class)
public @interface ApiResponse {
    String responseCode() default "200";
    String description() default "";
    Content[] content() default {};
    Header[] headers() default {};
}
