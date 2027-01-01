package no.beint.thim.spring;

import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;
import no.beint.thim.HtmlOutput;
import no.beint.thim.RenderContext;
import no.beint.thim.RequestDataValues;
import no.beint.thim.TemplateRenderer;
import no.beint.thim.TemplateSet;
import org.springframework.web.servlet.support.RequestContextUtils;
import org.springframework.web.servlet.support.RequestDataValueProcessor;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.Locale;
import java.util.Objects;
import java.util.ServiceLoader;
import java.util.concurrent.ConcurrentHashMap;

public final class ThimRenderer {
    private static final int DEFAULT_BUFFER_SIZE = 8 * 1024;
    private static final int MIN_BUFFER_SIZE = 4 * 1024;
    private static final int MAX_BUFFER_SIZE = 256 * 1024;

    private final List<TemplateSet> templates;
    private final TemplateRenderer renderer;
    private final RequestDataValueProcessor requestDataValueProcessor;
    private final List<ThimRenderObserver> observers;
    private final ConcurrentHashMap<Class<?>, Integer> bufferSizes = new ConcurrentHashMap<>();

    public ThimRenderer() {
        this((RequestDataValueProcessor) null);
    }

    public ThimRenderer(RequestDataValueProcessor requestDataValueProcessor) {
        this(requestDataValueProcessor, List.of());
    }

    public ThimRenderer(
            RequestDataValueProcessor requestDataValueProcessor,
            List<ThimRenderObserver> observers
    ) {
        this(
                ServiceLoader.load(TemplateSet.class).stream().map(ServiceLoader.Provider::get).toList(),
                requestDataValueProcessor,
                observers
        );
    }

    public ThimRenderer(List<TemplateSet> templates) {
        this(templates, null);
    }

    public ThimRenderer(List<TemplateSet> templates, RequestDataValueProcessor requestDataValueProcessor) {
        this(templates, requestDataValueProcessor, List.of());
    }

    public ThimRenderer(
            List<TemplateSet> templates,
            RequestDataValueProcessor requestDataValueProcessor,
            List<ThimRenderObserver> observers
    ) {
        this.templates = List.copyOf(templates);
        this.renderer = new TemplateRenderer(this.templates);
        this.requestDataValueProcessor = requestDataValueProcessor;
        this.observers = List.copyOf(observers);
    }

    public boolean supports(Class<?> modelType) {
        return renderer.supports(modelType);
    }

    public boolean supportsReturnType(Class<?> returnType) {
        return renderer.supportsReturnType(returnType);
    }

    public void render(Object model, HttpServletRequest request, HttpServletResponse response) throws IOException {
        if (observers.isEmpty()) {
            renderResponse(model, request, response);
            return;
        }
        var requestUri = Objects.requireNonNullElse(request.getRequestURI(), "");
        var render = new ThimRender(model.getClass(), ThimRender.Mode.SERVLET_RESPONSE, requestUri);
        started(render);
        try {
            renderResponse(model, request, response);
        } catch (Throwable failure) {
            failed(render, failure);
            throw failure;
        }
        succeeded(render);
    }

    private void renderResponse(Object model, HttpServletRequest request, HttpServletResponse response) throws IOException {
        var modelType = model.getClass();
        var templateSet = templateSetFor(model);
        var locale = RequestContextUtils.getLocale(request);
        var contextPath = Objects.requireNonNullElse(request.getContextPath(), "");
        var requestDataValues = templateSet.usesRequestDataValues(modelType)
                ? SpringRequestDataValues.create(request, response, requestDataValueProcessor)
                : RequestDataValues.NONE;
        var context = new RenderContext(locale, contextPath, requestDataValues);
        var initialSize = bufferSizes.getOrDefault(modelType, DEFAULT_BUFFER_SIZE);
        var output = HtmlOutput.buffered(initialSize);
        templateSet.render(model, context, output);
        recordBufferSize(modelType, initialSize, output.size());
        response.setCharacterEncoding(StandardCharsets.UTF_8.name());
        response.setContentType("text/html;charset=UTF-8");
        response.setContentLength(output.size());
        output.writeTo(response.getOutputStream());
    }

    private void recordBufferSize(Class<?> modelType, int currentSize, int renderedSize) {
        var target = Math.clamp((long) renderedSize + (renderedSize >>> 3), MIN_BUFFER_SIZE, MAX_BUFFER_SIZE);
        var next = renderedSize > currentSize ? target : ((currentSize * 3) + target) >>> 2;
        if (next != currentSize && (renderedSize > currentSize || Math.abs(next - currentSize) > (currentSize >>> 4))) {
            bufferSizes.put(modelType, next);
        }
    }

    public String renderToString(Object model, Locale locale) throws IOException {
        return renderToString(model, locale, "");
    }

    public String renderToString(Object model, Locale locale, String contextPath) throws IOException {
        if (observers.isEmpty()) {
            return renderString(model, locale, contextPath);
        }
        var render = new ThimRender(model.getClass(), ThimRender.Mode.STRING, "");
        started(render);
        try {
            var result = renderString(model, locale, contextPath);
            succeeded(render);
            return result;
        } catch (Throwable failure) {
            failed(render, failure);
            throw failure;
        }
    }

    private String renderString(Object model, Locale locale, String contextPath) throws IOException {
        return renderer.renderToString(model, locale, contextPath);
    }

    private void started(ThimRender render) {
        for (var observer : observers) {
            try {
                observer.started(render);
            } catch (Throwable ignored) {
            }
        }
    }

    private void succeeded(ThimRender render) {
        for (var observer : observers) {
            try {
                observer.succeeded(render);
            } catch (Throwable ignored) {
            }
        }
    }

    private void failed(ThimRender render, Throwable failure) {
        for (var observer : observers) {
            try {
                observer.failed(render, failure);
            } catch (Throwable ignored) {
            }
        }
    }

    private TemplateSet templateSetFor(Object model) {
        var modelType = model.getClass();
        for (var templateSet : templates) {
            if (templateSet.supports(modelType)) {
                return templateSet;
            }
        }
        throw new IllegalArgumentException("No compiled template for " + modelType.getName());
    }
}
