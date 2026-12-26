package no.beint.riss.spring;

import no.beint.riss.validation.RissValidator;
import org.springframework.context.MessageSource;
import org.springframework.context.i18n.LocaleContextHolder;
import org.springframework.validation.BindingResult;
import org.springframework.validation.Errors;
import org.springframework.validation.FieldError;
import org.springframework.validation.SmartValidator;

/**
 * Spring {@link SmartValidator} backed by Riss compile-time validators.
 */
public final class RissSpringValidator implements SmartValidator {
    private final RissValidator validator;
    private final MessageSource messageSource;

    public RissSpringValidator(RissValidator validator, MessageSource messageSource) {
        this.validator = validator;
        this.messageSource = messageSource;
    }

    @Override
    public boolean supports(Class<?> clazz) {
        return true;
    }

    @Override
    public void validate(Object target, Errors errors) {
        if (target == null) {
            return;
        }
        var nestedPath = errors.getNestedPath();
        var hasNestedPath = nestedPath != null && !nestedPath.isEmpty();
        validator.validate(target, "", (field, rawMessage) -> {
            var message = resolveMessage(rawMessage, messageSource);
            if (field == null || field.isEmpty()) {
                if (!hasNestedPath) {
                    errors.reject("riss.validation", message);
                } else if (errors instanceof BindingResult bindingResult) {
                    var fieldName = nestedPath.endsWith(".")
                            ? nestedPath.substring(0, nestedPath.length() - 1)
                            : nestedPath;
                    bindingResult.addError(new FieldError(
                            bindingResult.getObjectName(),
                            fieldName,
                            null,
                            false,
                            new String[]{"riss.validation"},
                            null,
                            message
                    ));
                } else {
                    errors.rejectValue("", "riss.validation", message);
                }
            } else if (errors instanceof BindingResult bindingResult) {
                var fieldName = !hasNestedPath ? field
                        : field.startsWith("[") && nestedPath.endsWith(".")
                                ? nestedPath.substring(0, nestedPath.length() - 1) + field
                                : nestedPath + field;
                bindingResult.addError(new FieldError(
                        bindingResult.getObjectName(),
                        fieldName,
                        null,
                        false,
                        new String[]{"riss.validation"},
                        null,
                        message
                ));
            } else {
                errors.rejectValue(field, "riss.validation", message);
            }
        });
    }

    @Override
    public void validate(Object target, Errors errors, Object... validationHints) {
        validate(target, errors);
    }

    static String resolveMessage(String rawMessage, MessageSource messageSource) {
        if (messageSource == null || rawMessage == null || rawMessage.length() < 3) {
            return rawMessage;
        }
        if (rawMessage.charAt(0) == '{' && rawMessage.charAt(rawMessage.length() - 1) == '}') {
            var key = rawMessage.substring(1, rawMessage.length() - 1);
            return messageSource.getMessage(key, null, rawMessage, LocaleContextHolder.getLocale());
        }
        return rawMessage;
    }
}
