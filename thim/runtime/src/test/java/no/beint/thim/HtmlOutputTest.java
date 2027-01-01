package no.beint.thim;

import org.junit.jupiter.api.Test;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.Random;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertSame;
import static org.junit.jupiter.api.Assertions.assertThrows;

class HtmlOutputTest {
    @Test
    void escapesHtmlSpecialsAndEncodesUtf8() throws IOException {
        assertEquals("Acme AS", render("Acme AS"));
        assertEquals("A &amp; B &lt;x&gt; &#39;y&#39; &quot;z&quot;", render("A & B <x> 'y' \"z\""));
        assertEquals("æøå", render("æøå"));
        assertEquals("", render((String) null));
    }

    @Test
    void replacesLoneSurrogates() throws IOException {
        assertEquals("\uFFFD", render("\uD800"));
        assertEquals("\uFFFD", render("\uDC00"));
        assertEquals("\uFFFDa", render("\uD800a"));
        assertEquals("\uFFFD😀", render("\uD800\uD83D\uDE00"));
    }

    @Test
    void writesAllPowerOfTwoAndTenLongBoundaries() throws IOException {
        var output = HtmlOutput.buffered(16);
        var expected = new StringBuilder();
        for (var bit = 0; bit < 63; bit++) {
            var power = 1L << bit;
            for (var candidate : new long[] {power - 1, power, -(power - 1), -power}) {
                output.text("|");
                output.text(candidate);
                expected.append('|').append(candidate);
            }
        }
        output.text("|");
        output.text(Long.MIN_VALUE);
        output.text("|");
        output.text(Long.MAX_VALUE);
        expected.append('|').append(Long.MIN_VALUE).append('|').append(Long.MAX_VALUE);
        assertEquals(expected.toString(), output.toUtf8String());
    }

    @Test
    void writesPrimitiveText() throws IOException {
        assertEquals("true", render(true));
        assertEquals("false", render(false));
        assertEquals("0", render(0));
        assertEquals("-42", render(-42));
        assertEquals("-9223372036854775808", render(Long.MIN_VALUE));
    }

    @Test
    void writesIntegersAcrossBufferBoundaries() throws IOException {
        var random = new Random(42);
        var values = new long[1000];
        values[0] = Long.MIN_VALUE;
        values[1] = Long.MAX_VALUE;
        values[2] = 0;
        values[3] = -1;
        var index = 4;
        for (var power = 1L; power <= 1_000_000_000_000_000_000L; power *= 10) {
            for (var delta = -1; delta <= 1; delta++) {
                values[index++] = power + delta;
                values[index++] = -power + delta;
            }
            if (power == 1_000_000_000_000_000_000L) break;
        }
        while (index < values.length) values[index++] = random.nextLong();

        for (var bufferSize = 4; bufferSize <= 32; bufferSize++) {
            var bytes = new ByteArrayOutputStream();
            var output = new HtmlOutput(bytes, bufferSize);
            var expected = new StringBuilder();
            for (var value : values) {
                output.text("|");
                output.text(value);
                expected.append('|').append(value);
            }
            output.flush();
            assertEquals(expected.toString(), bytes.toString(StandardCharsets.UTF_8), "bufferSize=" + bufferSize);
        }
    }

    @Test
    void copiesRawBytesAndSafeHtml() throws IOException {
        var bytes = new ByteArrayOutputStream();
        var output = new HtmlOutput(bytes);
        output.raw(new byte[] {'<', 'b', '>'}, 0, 3);
        output.raw((SafeHtml) null);
        output.raw(new SafeHtml("<i>ok</i>"));
        output.flush();
        assertEquals("<b><i>ok</i>", bytes.toString(StandardCharsets.UTF_8));
    }

    @Test
    void encodesSafeHtmlAcrossBufferBoundaries() throws IOException {
        var html = "<p>æøå — 日本語 😀 & \"ok\"</p>";
        var expected = html.getBytes(StandardCharsets.UTF_8);
        for (var bufferSize = 4; bufferSize <= 24; bufferSize++) {
            var bytes = new ByteArrayOutputStream();
            var output = new HtmlOutput(bytes, bufferSize);
            output.raw(new SafeHtml(html));
            output.flush();
            assertEquals(new String(expected, StandardCharsets.UTF_8), bytes.toString(StandardCharsets.UTF_8),
                    "bufferSize=" + bufferSize);
        }
        var lone = new ByteArrayOutputStream();
        var loneOut = new HtmlOutput(lone, 4);
        loneOut.raw(new SafeHtml("a\uD800b"));
        loneOut.flush();
        assertEquals("a?b", lone.toString(StandardCharsets.UTF_8));
    }

    @Test
    void escapesAllHtmlSpecialsAcrossBufferBoundaries() throws IOException {
        var input = "a=b?c@d&e<f>g'h\"iæ😀\uD800z";
        var expected = "a=b?c@d&amp;e&lt;f&gt;g&#39;h&quot;iæ😀\uFFFDz";
        for (var bufferSize = 4; bufferSize <= 24; bufferSize++) {
            var bytes = new ByteArrayOutputStream();
            var output = new HtmlOutput(bytes, bufferSize);
            output.text(input);
            output.flush();
            assertEquals(expected, bytes.toString(StandardCharsets.UTF_8), "bufferSize=" + bufferSize);
        }
    }

    @Test
    void mixesIntegerAndUtf8OutputAtEveryBufferOffset() throws IOException {
        var values = new long[] {0, 9, 10, 99, 100, -1, -10, Integer.MIN_VALUE, Integer.MAX_VALUE,
                Long.MIN_VALUE, Long.MAX_VALUE, -Long.MAX_VALUE};
        for (var bufferSize = 4; bufferSize <= 24; bufferSize++) {
            for (var offset = 0; offset <= bufferSize; offset++) {
                for (var value : values) {
                    var bytes = new ByteArrayOutputStream();
                    var output = new HtmlOutput(bytes, bufferSize);
                    var prefix = "x".repeat(offset);
                    output.text(prefix);
                    output.text(value);
                    output.text("æ😀&");
                    output.text((int) value);
                    output.raw(new byte[] {'!'}, 0, 1);
                    output.flush();
                    assertEquals(prefix + value + "æ😀&amp;" + (int) value + "!",
                            bytes.toString(StandardCharsets.UTF_8),
                            "bufferSize=" + bufferSize + ", offset=" + offset + ", value=" + value);
                }
            }
        }
    }

    @Test
    void propagatesDestinationFailuresDuringIntegerOutput() throws IOException {
        var failure = new IOException("destination failed");
        var destination = new OutputStream() {
            @Override
            public void write(int value) throws IOException {
                throw failure;
            }
        };
        for (var bufferSize : new int[] {4, 16, 32}) {
            var output = new HtmlOutput(destination, bufferSize);
            output.text("x".repeat(bufferSize));
            assertSame(failure, assertThrows(IOException.class, () -> output.text(Long.MAX_VALUE)));
        }
    }

    @Test
    void bufferedOutputMatchesStreamingAcrossGrowthBoundaries() throws IOException {
        var rawChunk = "<div>header-".repeat(20).getBytes(StandardCharsets.UTF_8);
        var escaped = "a&b<c>d'e\"f æøå 😀 \uD800 end";
        var safeHtml = new SafeHtml("<span>æøå — 日本語 😀 \uD800</span>");

        var expectedBytes = new ByteArrayOutputStream();
        var streaming = new HtmlOutput(expectedBytes, 16);
        streaming.raw(rawChunk, 0, rawChunk.length);
        streaming.text(escaped);
        streaming.raw(safeHtml);
        streaming.text(Long.MIN_VALUE);
        streaming.text(Long.MAX_VALUE);
        streaming.text(true);
        streaming.text(false);
        streaming.flush();
        var expected = expectedBytes.toString(StandardCharsets.UTF_8);
        var expectedLength = expectedBytes.size();

        for (var initialCapacity : new int[] {4, 7, 16, 64, 1024}) {
            var buffered = HtmlOutput.buffered(initialCapacity);
            buffered.raw(rawChunk, 0, rawChunk.length);
            buffered.text(escaped);
            buffered.raw(safeHtml);
            buffered.text(Long.MIN_VALUE);
            buffered.text(Long.MAX_VALUE);
            buffered.text(true);
            buffered.text(false);
            buffered.flush();

            assertEquals(expectedLength, buffered.size(), "initialCapacity=" + initialCapacity);
            assertEquals(expected, buffered.toUtf8String(), "initialCapacity=" + initialCapacity);
            var written = new ByteArrayOutputStream();
            buffered.writeTo(written);
            assertEquals(expected, written.toString(StandardCharsets.UTF_8), "initialCapacity=" + initialCapacity);
        }

        assertThrows(IllegalArgumentException.class, () -> HtmlOutput.buffered(3));
        assertThrows(IllegalStateException.class, streaming::size);
        assertThrows(IllegalStateException.class, streaming::toUtf8String);
        assertThrows(IllegalStateException.class, () -> streaming.writeTo(new ByteArrayOutputStream()));
    }

    private static String render(String value) throws IOException {
        var bytes = new ByteArrayOutputStream();
        var output = new HtmlOutput(bytes);
        output.text(value);
        output.flush();
        return bytes.toString(StandardCharsets.UTF_8);
    }

    private static String render(boolean value) throws IOException {
        var bytes = new ByteArrayOutputStream();
        var output = new HtmlOutput(bytes);
        output.text(value);
        output.flush();
        return bytes.toString(StandardCharsets.UTF_8);
    }

    private static String render(long value) throws IOException {
        var bytes = new ByteArrayOutputStream();
        var output = new HtmlOutput(bytes);
        output.text(value);
        output.flush();
        return bytes.toString(StandardCharsets.UTF_8);
    }
}
