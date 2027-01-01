package org.springframework.context.event; import java.lang.annotation.*; @Retention(RetentionPolicy.RUNTIME) public @interface EventListener { Class<?>[] classes() default {}; }
