package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.METHOD})
public @interface Operation {
    String operationId() default "";
    String summary() default "";
    String description() default "";
    boolean hidden() default false;
    boolean deprecated() default false;
    ApiResponse[] responses() default {};
}
