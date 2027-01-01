package no.beint.riss.spring;

import no.beint.riss.validation.RissValidator;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.boot.autoconfigure.AutoConfiguration;
import org.springframework.boot.autoconfigure.condition.ConditionalOnClass;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnWebApplication;
import org.springframework.boot.webmvc.autoconfigure.WebMvcRegistrations;
import org.springframework.context.MessageSource;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.validation.Validator;
import org.springframework.web.servlet.config.annotation.WebMvcConfigurer;
import org.springframework.web.servlet.mvc.method.annotation.RequestMappingHandlerAdapter;

@AutoConfiguration(beforeName = "org.springframework.boot.webmvc.autoconfigure.WebMvcAutoConfiguration")
@ConditionalOnWebApplication
public class RissAutoConfiguration {
    @Bean
    @ConditionalOnMissingBean
    RissValidator rissValidator() {
        return RissValidator.load();
    }

    @Bean
    @ConditionalOnMissingBean
    RissSpringValidator rissSpringValidator(RissValidator validator, ObjectProvider<MessageSource> messageSource) {
        return new RissSpringValidator(validator, messageSource.getIfAvailable());
    }

    @Bean
    WebMvcConfigurer rissValidationMvcConfigurer(RissSpringValidator validator) {
        return new WebMvcConfigurer() {
            @Override
            public Validator getValidator() {
                return validator;
            }
        };
    }

    @Bean
    @ConditionalOnMissingBean
    RissValidationExceptionHandler rissValidationExceptionHandler() {
        return new RissValidationExceptionHandler();
    }

    @Configuration(proxyBeanMethods = false)
    @ConditionalOnClass(WebMvcRegistrations.class)
    static class RissWebMvcRegistrationsConfiguration {
        @Bean
        @ConditionalOnMissingBean(WebMvcRegistrations.class)
        WebMvcRegistrations rissWebMvcRegistrations(
                RissValidator validator,
                ObjectProvider<MessageSource> messageSource
        ) {
            return new WebMvcRegistrations() {
                @Override
                public RequestMappingHandlerAdapter getRequestMappingHandlerAdapter() {
                    return new RissRequestMappingHandlerAdapter(validator, messageSource.getIfAvailable());
                }
            };
        }
    }
}
