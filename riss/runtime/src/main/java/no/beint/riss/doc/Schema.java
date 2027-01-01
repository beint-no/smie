package no.beint.riss.doc;

import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;

@Retention(RetentionPolicy.SOURCE)
@Target({ElementType.TYPE, ElementType.FIELD, ElementType.METHOD, ElementType.PARAMETER, ElementType.TYPE_USE, ElementType.ANNOTATION_TYPE})
public @interface Schema {
    String name() default "";
    String description() default "";
    String ref() default "";
    Class<?> implementation() default Void.class;
    String type() default "";
    String format() default "";
    String defaultValue() default "";
    String example() default "";
    String[] allowableValues() default {};
    String pattern() default "";
    int minLength() default 0;
    int maxLength() default Integer.MAX_VALUE;
    String minimum() default "";
    String maximum() default "";
    double multipleOf() default 0;
    boolean hidden() default false;
    boolean nullable() default false;
    boolean deprecated() default false;
    RequiredMode requiredMode() default RequiredMode.AUTO;
    AccessMode accessMode() default AccessMode.AUTO;

    enum RequiredMode { AUTO, REQUIRED, NOT_REQUIRED }
    enum AccessMode { AUTO, READ_ONLY, WRITE_ONLY, READ_WRITE }
}
