package no.beint.thim;

import java.io.IOException;
import java.io.OutputStream;
import java.io.UncheckedIOException;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import java.util.Objects;

public final class HtmlOutput {
    private static final int MAX_BUFFER_SIZE = Integer.MAX_VALUE - 8;
    private static final long HTML_SPECIAL_MASK =
            (1L << '&') | (1L << '\'') | (1L << '<') | (1L << '>') | (1L << '"');
    private static final byte[] AMPERSAND = "&amp;".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] APOSTROPHE = "&#39;".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] GREATER_THAN = "&gt;".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] LESS_THAN = "&lt;".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] QUOTATION_MARK = "&quot;".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] TRUE = "true".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] FALSE = "false".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] MIN_LONG = "-9223372036854775808".getBytes(StandardCharsets.US_ASCII);
    private static final byte[] DIGIT_PAIRS = (
            "0001020304050607080910111213141516171819"
                    + "2021222324252627282930313233343536373839"
                    + "4041424344454647484950515253545556575859"
                    + "6061626364656667686970717273747576777879"
                    + "8081828384858687888990919293949596979899"
    ).getBytes(StandardCharsets.US_ASCII);
    private static final long[] POWERS_OF_TEN = {
            0L, 10L, 100L, 1_000L, 10_000L, 100_000L, 1_000_000L, 10_000_000L, 100_000_000L,
            1_000_000_000L, 10_000_000_000L, 100_000_000_000L, 1_000_000_000_000L,
            10_000_000_000_000L, 100_000_000_000_000L, 1_000_000_000_000_000L,
            10_000_000_000_000_000L, 100_000_000_000_000_000L, 1_000_000_000_000_000_000L
    };

    private final OutputStream destination;
    private byte[] buffer;
    private int position;

    public HtmlOutput(OutputStream destination) {
        this(destination, 16 * 1024);
    }

    public HtmlOutput(OutputStream destination, int bufferSize) {
        this.destination = Objects.requireNonNull(destination);
        if (bufferSize < 4) {
            throw new IllegalArgumentException("bufferSize must be at least 4");
        }
        buffer = new byte[bufferSize];
    }

    private HtmlOutput(int initialCapacity) {
        this.destination = null;
        this.buffer = new byte[initialCapacity];
    }

    public static HtmlOutput buffered(int initialCapacity) {
        if (initialCapacity < 4) {
            throw new IllegalArgumentException("initialCapacity must be at least 4");
        }
        return new HtmlOutput(initialCapacity);
    }

    public int size() {
        requireBuffered();
        return position;
    }

    public void writeTo(OutputStream destination) throws IOException {
        requireBuffered();
        Objects.requireNonNull(destination);
        if (position > 0) {
            destination.write(buffer, 0, position);
        }
    }

    public String toUtf8String() {
        requireBuffered();
        return new String(buffer, 0, position, StandardCharsets.UTF_8);
    }

    public void raw(byte[] value, int offset, int length) throws IOException {
        Objects.checkFromIndexSize(offset, length, value.length);
        if (length > buffer.length - position) {
            if (destination == null) {
                grow(length);
            } else if (length >= buffer.length) {
                flushBuffer();
                destination.write(value, offset, length);
                return;
            } else {
                flushBuffer();
            }
        }
        System.arraycopy(value, offset, buffer, position, length);
        position += length;
    }

    public void text(Object value) throws IOException {
        if (value != null) {
            text(value.toString());
        }
    }

    public void raw(SafeHtml value) throws IOException {
        if (value == null) {
            return;
        }
        var html = value.value();
        var length = html.length();
        var buf = buffer;
        var pos = position;
        if (length <= buf.length - pos) {
            for (var index = 0; index < length; index++) {
                var character = html.charAt(index);
                if (character >= 0x80) {
                    position = pos;
                    rawSlow(html, index, length);
                    return;
                }
                buf[pos++] = (byte) character;
            }
            position = pos;
            return;
        }
        rawSlow(html, 0, length);
    }

    private void rawSlow(String html, int index, int length) throws IOException {
        var buf = buffer;
        var limit = buf.length;
        var pos = position;
        for (; index < length; index++) {
            var character = html.charAt(index);
            if (character < 0x80) {
                if (pos == limit) {
                    position = pos;
                    flushOrGrow(length - index);
                    buf = buffer;
                    limit = buf.length;
                    pos = position;
                }
                buf[pos++] = (byte) character;
                continue;
            }
            if (limit - pos < 4) {
                position = pos;
                flushOrGrow(4);
                buf = buffer;
                limit = buf.length;
                pos = position;
            }
            if (character < 0x800) {
                buf[pos] = (byte) (0xc0 | character >> 6);
                buf[pos + 1] = (byte) (0x80 | character & 0x3f);
                pos += 2;
            } else if (Character.isHighSurrogate(character) && index + 1 < length
                    && Character.isLowSurrogate(html.charAt(index + 1))) {
                var codePoint = Character.toCodePoint(character, html.charAt(++index));
                buf[pos] = (byte) (0xf0 | codePoint >> 18);
                buf[pos + 1] = (byte) (0x80 | codePoint >> 12 & 0x3f);
                buf[pos + 2] = (byte) (0x80 | codePoint >> 6 & 0x3f);
                buf[pos + 3] = (byte) (0x80 | codePoint & 0x3f);
                pos += 4;
            } else if (Character.isSurrogate(character)) {
                buf[pos++] = '?';
            } else {
                buf[pos] = (byte) (0xe0 | character >> 12);
                buf[pos + 1] = (byte) (0x80 | character >> 6 & 0x3f);
                buf[pos + 2] = (byte) (0x80 | character & 0x3f);
                pos += 3;
            }
        }
        position = pos;
    }

    public void text(boolean value) throws IOException {
        var bytes = value ? TRUE : FALSE;
        raw(bytes, 0, bytes.length);
    }

    public void text(int value) throws IOException {
        text((long) value);
    }

    public void text(long value) throws IOException {
        if (value == Long.MIN_VALUE) {
            raw(MIN_LONG, 0, MIN_LONG.length);
            return;
        }
        var negative = value < 0;
        if (negative) value = -value;
        var approx = ((64 - Long.numberOfLeadingZeros(value | 1L)) * 1233) >>> 12;
        var length = approx + (value >= POWERS_OF_TEN[approx] ? 1 : 0);
        if (negative) length++;
        if (length > buffer.length - position) {
            if (destination == null) {
                grow(length);
            } else if (length > buffer.length) {
                writeLongSlow(value, negative);
                return;
            } else {
                flushBuffer();
            }
        }
        var end = position + length;
        var index = end;
        var buf = buffer;
        while (value >= 100) {
            var q = value / 100;
            var r = (int) (value - q * 100) << 1;
            value = q;
            buf[--index] = DIGIT_PAIRS[r + 1];
            buf[--index] = DIGIT_PAIRS[r];
        }
        if (value >= 10) {
            var r = (int) value << 1;
            buf[--index] = DIGIT_PAIRS[r + 1];
            buf[--index] = DIGIT_PAIRS[r];
        } else {
            buf[--index] = (byte) ('0' + value);
        }
        if (negative) buf[position] = '-';
        position = end;
    }

    private void writeLongSlow(long value, boolean negative) throws IOException {
        if (negative) byteValue('-');
        var divisor = 1L;
        for (var remaining = value; remaining >= 10; remaining /= 10) divisor *= 10;
        do {
            byteValue((int) ('0' + value / divisor));
            value %= divisor;
            divisor /= 10;
        } while (divisor != 0);
    }

    public void text(float value) throws IOException {
        text(Float.toString(value));
    }

    public void text(double value) throws IOException {
        text(Double.toString(value));
    }

    public void text(String value) throws IOException {
        if (value == null) {
            return;
        }
        var length = value.length();
        var buf = buffer;
        var pos = position;
        if (length <= buf.length - pos) {
            for (var index = 0; index < length; index++) {
                var character = value.charAt(index);
                if (character >= 0x80 || (character < 64 && (HTML_SPECIAL_MASK & (1L << character)) != 0)) {
                    position = pos;
                    textSlow(value, index, length);
                    return;
                }
                buf[pos++] = (byte) character;
            }
            position = pos;
            return;
        }
        textSlow(value, 0, length);
    }

    private void textSlow(String value, int index, int length) throws IOException {
        var buf = buffer;
        var limit = buf.length;
        var pos = position;
        for (; index < length; index++) {
            var character = value.charAt(index);
            if (character < 0x80 && (character >= 64 || (HTML_SPECIAL_MASK & (1L << character)) == 0)) {
                if (pos == limit) {
                    position = pos;
                    flushOrGrow(length - index);
                    buf = buffer;
                    limit = buf.length;
                    pos = position;
                }
                buf[pos++] = (byte) character;
                continue;
            }
            if (character < 0x80) {
                if (limit - pos < 6) {
                    position = pos;
                    if (destination != null && limit < 6) {
                        var entity = switch (character) {
                            case '&' -> AMPERSAND;
                            case '\'' -> APOSTROPHE;
                            case '>' -> GREATER_THAN;
                            case '<' -> LESS_THAN;
                            default -> QUOTATION_MARK;
                        };
                        raw(entity, 0, entity.length);
                        buf = buffer;
                        limit = buf.length;
                        pos = position;
                        continue;
                    }
                    flushOrGrow(6);
                    buf = buffer;
                    limit = buf.length;
                    pos = position;
                }
                switch (character) {
                    case '&' -> {
                        buf[pos] = '&';
                        buf[pos + 1] = 'a';
                        buf[pos + 2] = 'm';
                        buf[pos + 3] = 'p';
                        buf[pos + 4] = ';';
                        pos += 5;
                    }
                    case '\'' -> {
                        buf[pos] = '&';
                        buf[pos + 1] = '#';
                        buf[pos + 2] = '3';
                        buf[pos + 3] = '9';
                        buf[pos + 4] = ';';
                        pos += 5;
                    }
                    case '>' -> {
                        buf[pos] = '&';
                        buf[pos + 1] = 'g';
                        buf[pos + 2] = 't';
                        buf[pos + 3] = ';';
                        pos += 4;
                    }
                    case '<' -> {
                        buf[pos] = '&';
                        buf[pos + 1] = 'l';
                        buf[pos + 2] = 't';
                        buf[pos + 3] = ';';
                        pos += 4;
                    }
                    default -> {
                        buf[pos] = '&';
                        buf[pos + 1] = 'q';
                        buf[pos + 2] = 'u';
                        buf[pos + 3] = 'o';
                        buf[pos + 4] = 't';
                        buf[pos + 5] = ';';
                        pos += 6;
                    }
                }
            } else {
                if (limit - pos < 4) {
                    position = pos;
                    flushOrGrow(4);
                    buf = buffer;
                    limit = buf.length;
                    pos = position;
                }
                if (character < 0x800) {
                    buf[pos] = (byte) (0xc0 | character >> 6);
                    buf[pos + 1] = (byte) (0x80 | character & 0x3f);
                    pos += 2;
                } else if (Character.isHighSurrogate(character) && index + 1 < length
                        && Character.isLowSurrogate(value.charAt(index + 1))) {
                    var codePoint = Character.toCodePoint(character, value.charAt(++index));
                    buf[pos] = (byte) (0xf0 | codePoint >> 18);
                    buf[pos + 1] = (byte) (0x80 | codePoint >> 12 & 0x3f);
                    buf[pos + 2] = (byte) (0x80 | codePoint >> 6 & 0x3f);
                    buf[pos + 3] = (byte) (0x80 | codePoint & 0x3f);
                    pos += 4;
                } else if (Character.isSurrogate(character)) {
                    buf[pos] = (byte) 0xef;
                    buf[pos + 1] = (byte) 0xbf;
                    buf[pos + 2] = (byte) 0xbd;
                    pos += 3;
                } else {
                    buf[pos] = (byte) (0xe0 | character >> 12);
                    buf[pos + 1] = (byte) (0x80 | character >> 6 & 0x3f);
                    buf[pos + 2] = (byte) (0x80 | character & 0x3f);
                    pos += 3;
                }
            }
        }
        position = pos;
    }

    public void flush() throws IOException {
        if (destination != null) {
            flushBuffer();
            destination.flush();
        }
    }

    public static byte[] resource(Class<?> owner, String name) {
        try (var input = owner.getResourceAsStream(name)) {
            if (input == null) {
                throw new IllegalStateException("Missing generated template resource " + name);
            }
            return input.readAllBytes();
        } catch (IOException exception) {
            throw new UncheckedIOException(exception);
        }
    }

    private void byteValue(int value) throws IOException {
        if (position == buffer.length) {
            flushOrGrow(1);
        }
        buffer[position++] = (byte) value;
    }

    private void flushOrGrow(int needed) throws IOException {
        if (destination != null) {
            flushBuffer();
        } else {
            grow(needed);
        }
    }

    private void grow(int needed) {
        var required = position + needed;
        if (required < 0) {
            throw new OutOfMemoryError("Required buffer size exceeds maximum array size");
        }
        var newLength = buffer.length << 1;
        if (newLength < 0 || newLength > MAX_BUFFER_SIZE) {
            newLength = required > MAX_BUFFER_SIZE ? Integer.MAX_VALUE : MAX_BUFFER_SIZE;
        }
        if (newLength < required) {
            newLength = required;
        }
        buffer = Arrays.copyOf(buffer, newLength);
    }

    private void flushBuffer() throws IOException {
        if (position == 0) {
            return;
        }
        destination.write(buffer, 0, position);
        position = 0;
    }

    private void requireBuffered() {
        if (destination != null) {
            throw new IllegalStateException("HtmlOutput is streaming to an OutputStream");
        }
    }
}
