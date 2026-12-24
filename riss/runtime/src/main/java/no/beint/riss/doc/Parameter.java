package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.PARAMETER, ElementType.FIELD, ElementType.METHOD})
public @interface Parameter {
    String description() default "";
    String example() default "";
    boolean hidden() default false;
    boolean required() default false;
    Schema schema() default @Schema;
    ArraySchema array() default @ArraySchema;
    ParameterStyle style() default ParameterStyle.DEFAULT;
    Explode explode() default Explode.DEFAULT;
}
