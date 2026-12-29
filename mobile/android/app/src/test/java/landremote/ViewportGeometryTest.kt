package landremote

import org.json.JSONArray
import org.junit.Assert.*
import org.junit.Test
import java.io.File

class ViewportGeometryTest {
    private fun JSONArray.rect() = PixelRect(getInt(0), getInt(1), getInt(2), getInt(3))

    @Test fun allSharedFixtures() {
        // Gradle supplies an absolute path. Fall back to the app module's Java source root.
        val fixture = System.getProperty("viewportGolden")?.let { File(it) }
            ?: File("src/test/java", "../../../../../../testdata/viewport-geometry-golden.json")
        assertEquals("viewport-geometry-golden.json", fixture.name)
        val cases = JSONArray(fixture.readText(Charsets.UTF_8))
        assertTrue(cases.length() > 0)
        for (i in 0 until cases.length()) {
            val case = cases.getJSONObject(i)
            val holes = case.optJSONArray("holes") ?: JSONArray()
            val viewport = ViewportGeometry(
                source = case.getJSONArray("source").rect(),
                visible = case.getJSONArray("visible").rect(),
                dest = case.getJSONArray("dest").rect(),
                revision = case.getString("revision").toULong(),
                holes = List(holes.length()) { holes.getJSONArray(it).rect() },
            )
            val samples = case.getJSONArray("samples")
            assertTrue(samples.length() > 0)
            for (j in 0 until samples.length()) {
                val sample = samples.getJSONObject(j)
                val p = sample.getJSONArray("point")
                val mapped = viewport.map(
                    p.getDouble(0), p.getDouble(1), sample.getString("revision").toULong(),
                )
                assertTrue(sample.has("expected"))
                val expected = if (sample.isNull("expected")) null else {
                    val e = sample.getJSONArray("expected")
                    PixelPoint(e.getInt(0), e.getInt(1))
                }
                assertEquals(case.getString("name") + " sample " + j, expected, mapped)
            }
        }
    }

    @Test fun inwardFitAndGestureInsetsPreserveHoles() {
        val safe = SafeInsets(left = 20, top = 10, right = 20, bottom = 10)
            .union(SafeInsets(left = 8, bottom = 10))
        val holes = mutableListOf(PixelRect(40, 90, 80, 48))
        val view = checkNotNull(ViewportGeometry.fit(
            PixelRect(0, 0, 1920, 1080), 1000, 701, ULong.MAX_VALUE, safe, holes,
        ))
        assertEquals(PixelRect(20, 80, 960, 540), view.dest)
        holes.clear()
        assertNull(view.map(40.0, 90.0, ULong.MAX_VALUE))
        assertNull(view.map(39.999, 90.0, ULong.MAX_VALUE - 1uL))
        assertEquals(PixelPoint(0, 0), view.map(20.0, 80.0, ULong.MAX_VALUE))
        assertNull(ViewportGeometry.fit(view.visible, 40, 50, 1uL, safe))
        assertNull(ViewportGeometry.fit(view.visible, 1024, 768, 0uL))
    }

    @Test fun malformedOrNonfiniteNeverMaps() {
        val top = Int.MAX_VALUE
        val p = top.toDouble()
        val rect = PixelRect(top - 1, top - 1, 2, 2)
        val view = ViewportGeometry(rect, rect, rect, 1uL)
        assertEquals(PixelPoint(top, top), view.map(p + 0.5, p + 0.5, 1uL))
        for (bad in listOf(Double.NaN, Double.POSITIVE_INFINITY, Double.NEGATIVE_INFINITY, p + 1)) {
            assertNull(view.map(bad, p, 1uL))
            assertNull(view.map(p, bad, 1uL))
        }
        val invalid = listOf(
            ViewportGeometry(rect, rect, rect.copy(width = 3), 1uL),
            ViewportGeometry(rect, rect.copy(width = 1), rect, 1uL),
            ViewportGeometry(rect, rect, rect, 1uL, listOf(rect.copy(height = 0))),
            ViewportGeometry(rect.copy(x = -1), rect, rect, 1uL),
        )
        for (geometry in invalid) assertNull(geometry.map(p, p, 1uL))
    }

    @Test fun encodedLetterboxAndImeInsetsAreExcluded() {
        val layout = checkNotNull(ViewportGeometry.fit(PixelRect(2, 2, 200, 100), 400, 400, 3uL,
            SafeInsets(top = 50, bottom = 150)))
        val video = checkNotNull(layout.video(PixelRect(20, 10, 160, 80)))
        assertNull(video.map(39.99, 70.0, 3uL))
        assertNull(video.map(40.0, 230.0, 3uL))
        assertEquals(PixelPoint(20, 10), video.map(40.0, 70.0, 3uL))
        assertEquals(PixelPoint(359, 229), video.overlay(PixelPoint(179, 89)))
        assertNull(video.map(40.0, 70.0, 2uL))
    }
}
