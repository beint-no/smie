package no.beint.riss.example;

import no.beint.riss.SpecSets;
import no.beint.riss.validation.RissValidator;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.ApplicationContext;

import static org.junit.jupiter.api.Assertions.assertNotNull;

@SpringBootTest
class AgentsOnlyApplicationTest {
    @Test
    void validationAndAgentDiscoveryAreAvailable(@Autowired ApplicationContext context) {
        assertNotNull(context.getBean(RissValidator.class));
        assertNotNull(SpecSets.required(null).agentsJson());
    }
}
