package no.beint.riss.spring;

import no.beint.riss.validation.RissValidator;
import no.beint.riss.validation.ValidatorSet;
import org.junit.jupiter.api.Test;
import org.springframework.validation.AbstractErrors;
import org.springframework.validation.BeanPropertyBindingResult;
import org.springframework.validation.FieldError;
import org.springframework.validation.ObjectError;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;

class RissSpringValidatorTest {
    @Test
    void preservesNestedPathOnBindingResult() {
        ValidatorSet set = () -> Map.of(
                Address.class, (target, prefix, sink, root) -> {
                    var address = (Address) target;
                    if (address.street.isBlank()) {
                        sink.reject(prefix.isEmpty() ? "street" : prefix + ".street", "must not be blank");
                    }
                    if (address.invalid) {
                        sink.reject(prefix, "invalid address");
                    }
                }
        );
        var springValidator = new RissSpringValidator(new RissValidator(List.of(set)), null);
        var parent = new Order(new Address(" ", true), List.of(new Address(" ", false)));

        var bindingResult = new BeanPropertyBindingResult(parent, "order");
        bindingResult.pushNestedPath("address");
        springValidator.validate(parent.address, bindingResult);
        bindingResult.popNestedPath();

        assertNull(bindingResult.getFieldError("street"));
        assertNotNull(bindingResult.getFieldError("address.street"));
        assertEquals("must not be blank", bindingResult.getFieldError("address.street").getDefaultMessage());
        assertNotNull(bindingResult.getFieldError("address"));
        assertEquals("invalid address", bindingResult.getFieldError("address").getDefaultMessage());
        assertEquals(0, bindingResult.getGlobalErrorCount());

        var indexedResult = new BeanPropertyBindingResult(parent, "order");
        indexedResult.pushNestedPath("items");
        springValidator.validate(parent.items, indexedResult);
        indexedResult.popNestedPath();

        assertNotNull(indexedResult.getFieldError("items[0].street"));
        assertEquals("must not be blank", indexedResult.getFieldError("items[0].street").getDefaultMessage());

        var plainErrors = new RecordingErrors("order");
        plainErrors.pushNestedPath("address");
        springValidator.validate(parent.address, plainErrors);
        plainErrors.popNestedPath();

        assertNotNull(plainErrors.getFieldError("address.street"));
        assertNotNull(plainErrors.getFieldError("address"));
        assertEquals(0, plainErrors.getGlobalErrorCount());
    }

    static final class RecordingErrors extends AbstractErrors {
        private final String objectName;
        private final List<ObjectError> globalErrors = new ArrayList<>();
        private final List<FieldError> fieldErrors = new ArrayList<>();

        RecordingErrors(String objectName) {
            this.objectName = objectName;
        }

        @Override
        public String getObjectName() {
            return objectName;
        }

        @Override
        public void reject(String errorCode, Object[] errorArgs, String defaultMessage) {
            globalErrors.add(new ObjectError(objectName, new String[]{errorCode}, errorArgs, defaultMessage));
        }

        @Override
        public void rejectValue(String field, String errorCode, Object[] errorArgs, String defaultMessage) {
            if (getNestedPath().isEmpty() && (field == null || field.isEmpty())) {
                reject(errorCode, errorArgs, defaultMessage);
                return;
            }
            fieldErrors.add(new FieldError(objectName, fixedField(field), null, false, new String[]{errorCode}, errorArgs, defaultMessage));
        }

        @Override
        public List<ObjectError> getGlobalErrors() {
            return List.copyOf(globalErrors);
        }

        @Override
        public List<FieldError> getFieldErrors() {
            return List.copyOf(fieldErrors);
        }

        @Override
        public Object getFieldValue(String field) {
            return null;
        }
    }

    static final class Address {
        final String street;
        final boolean invalid;

        Address(String street, boolean invalid) {
            this.street = street;
            this.invalid = invalid;
        }

        public String getStreet() {
            return street;
        }
    }

    static final class Order {
        final Address address;
        final List<Address> items;

        Order(Address address, List<Address> items) {
            this.address = address;
            this.items = items;
        }

        public Address getAddress() {
            return address;
        }

        public List<Address> getItems() {
            return items;
        }
    }
}
