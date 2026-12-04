"""Apply the Ether changes to the verified libbluray 1.3.4 source."""
from pathlib import Path


def replace(file, before, after):
    path = Path(file)
    content = path.read_text()
    if content.count(before) != 1:
        raise SystemExit(f"Unexpected libbluray source: {file}")
    path.write_text(content.replace(before, after))


# Remove the optional dynamic AACS/BD+ loaders and keep only pass-through disc IO.
for name in ("aacs", "bdplus"):
    Path(f"src/libbluray/disc/{name}.c").write_text(
        "typedef int ether_disabled_disc_decoder;\n")

Path("src/libbluray/disc/dec.c").write_text(r"""/* Clear backups only. */
#include "dec.h"
#include "enc_info.h"
#include <string.h>
BD_DEC *dec_init(struct dec_dev *dev, struct bd_enc_info *info,
                 const char *keys, void *regs, void *read, void *write)
{
    (void)dev; (void)keys; (void)regs; (void)read; (void)write;
    memset(info, 0, sizeof(*info));
    return NULL;
}
void dec_close(BD_DEC **p) { *p = NULL; }
const uint8_t *dec_data(BD_DEC *p, int type) { (void)p; (void)type; return NULL; }
const uint8_t *dec_disc_id(BD_DEC *p) { (void)p; return NULL; }
void dec_start(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
void dec_title(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
void dec_application(BD_DEC *p, uint32_t n) { (void)p; (void)n; }
struct bd_file_s *dec_open_stream(BD_DEC *p, struct bd_file_s *fp, uint32_t id)
{ (void)p; (void)id; return fp; }
""")

replace("src/libbluray/bluray.c", "int bd_play(BLURAY *bd)\n", "int bd_play_from(BLURAY *bd, unsigned title)\n")
replace("src/libbluray/bluray.c", "    /* start playback from FIRST PLAY title */\n\n    result = _play_title(bd, BLURAY_TITLE_FIRST_PLAY);",
        """    /* A direct initial top-menu/title start skips first play. */
    if (title != BLURAY_TITLE_FIRST_PLAY)
        bd->title_type = title_hdmv;
    result = _play_title(bd, title);""")
replace("src/libbluray/bluray.c", "static int _try_play_title(BLURAY *bd, unsigned title)",
        "int bd_play(BLURAY *bd) { return bd_play_from(bd, BLURAY_TITLE_FIRST_PLAY); }\n\n"
        "static int _try_play_title(BLURAY *bd, unsigned title)")
replace("src/libbluray/bluray.h", "int  bd_play(BLURAY *bd);",
        "int  bd_play(BLURAY *bd);\nint bd_play_from(BLURAY *bd, unsigned title);")

java = "src/libbluray/bdj/java/org/videolan/"
replace("src/libbluray/bdj/java/java/awt/BDGraphicsBase.java",
        "        if ((sw == 0) || (sh == 0) || (dw == 0) || (dh == 0))",
        """        // Match AWT's no-op for an absent image.
        if (img == null) {
            return true;
        }

        if ((sw == 0) || (sh == 0) || (dw == 0) || (dh == 0))""")
replace(java + "Libbluray.java", 'System.setProperty("bluray.network.connected", "YES");',
        'System.setProperty("bluray.network.connected", "NO");')
# The legacy SocketImplFactory uses a removed Java 17 no-arg constructor.
# The SecurityManager and OS sandbox prohibit connections independently.
replace(java + "Libbluray.java", '''        /* hook sockets (limit network connections) */
        try {
            BDJSocketFactory.init();
        } catch (Throwable t) {
            System.err.println("Hooking socket factory failed: " + t + "\\n" + Logger.dumpStack(t));
        }

''', "")
replace(java + "BDJSecurityManager.java", '''        String enable = System.getProperty("bluray.network.connected");
        if (enable != null && enable.equals("YES"))
            return;
        deny(perm);''', "        deny(perm);")
file = "src/libbluray/bdj/bdj.c"
replace(file, '      option[n++].optionString = str_dup("--add-exports=java.base/org.dvb.ui=java.desktop");',
        '''      option[n++].optionString = str_dup("--add-exports=java.base/org.dvb.ui=java.desktop");
      option[n++].optionString = str_dup("--add-exports=java.base/org.havi.ui=java.desktop");''')
replace(file, '        "jre/lib/jli", "lib/jli",', '        "lib", "jre/lib/jli", "lib/jli",')
replace(file, '("-Xms256M");', '("-Xms32M");')
replace(file, '("-Xss2048k");', '''("-Xss512k");
    option[n++].optionString = str_printf("-Djava.io.tmpdir=%s", getenv("TMPDIR") ? getenv("TMPDIR") : "/tmp");
    option[n++].optionString = str_dup("-XX:+UseSerialGC");
    option[n++].optionString = str_dup("-XX:ActiveProcessorCount=2");
    option[n++].optionString = str_dup("-XX:ReservedCodeCacheSize=48m");
    option[n++].optionString = str_dup("-XX:CompressedClassSpaceSize=64m");
    option[n++].optionString = str_dup("-XX:MaxMetaspaceSize=96m");
    option[n++].optionString = str_dup("-XX:MaxDirectMemorySize=32m");''')

file = "src/libbluray/bdj/native/java_awt_BDFontMetrics.c"
replace(file, "#include <jni.h>", '#include <jni.h>\n#include <strings.h>\n#include "util/strutl.h"')
replace(file, '    BD_DEBUG(DBG_BDJ | DBG_CRIT, "BD-J font config support not compiled in\\n");',
        '''    /* Deterministic offscreen logical fonts, independent of the host's desktop. */
    const char *dir = getenv("ETHER_BDJ_FONTS");
    if (dir) {
        const char *family = "Sans";
        if (!strcasecmp(font_family, "serif") || !strcasecmp(font_family, "dejavu serif"))
            family = "Serif";
        if (!strncasecmp(font_family, "mono", 4) || !strcasecmp(font_family, "dejavu sans mono"))
            family = "SansMono";
        const char *style = "";
        if (font_style & 2) {
            const int serif = !strcmp(family, "Serif");
            style = (font_style & 1) ? (serif ? "-BoldItalic" : "-BoldOblique")
                                     : (serif ? "-Italic" : "-Oblique");
        } else if (font_style & 1) {
            style = "-Bold";
        }
        filename = str_printf("%s/DejaVu%s%s.ttf", dir, family, style);
    }''')
replace(java + "Libbluray.java", '            case 406: key = HRcEvent.VK_COLORED_KEY_3; break;', '''
            case 406: key = HRcEvent.VK_COLORED_KEY_3; break;
            case 413: key = HRcEvent.VK_STOP; break;
            case 415: key = HRcEvent.VK_PLAY; break;
            case 424: key = HRcEvent.VK_TRACK_PREV; break;
            case 425: key = HRcEvent.VK_TRACK_NEXT; break;
            case 461: key = KeyEvent.VK_ESCAPE; break;
            case 19: key = KeyEvent.VK_PAUSE; break;''')

# Xlets may register their mouse handlers only when HAVi reports a device.
replace("src/libbluray/bdj/java/org/havi/ui/event/HMouseCapabilities.java",
        "        return false;", "        return true;")

file = "src/libbluray/bdj/java/java/awt/BDJHelper.java"
replace(file, """        Component focusOwner = KeyboardFocusManager.getCurrentKeyboardFocusManager().getGlobalFocusOwner();
        if (focusOwner != null) {
            EventQueue eq = BDToolkit.getEventQueue(focusOwner);
            if (eq != null) {
                long when = System.currentTimeMillis();
                try {
                    eq.postEvent(new MouseEvent(focusOwner, id, when, mouseMask, mouseX, mouseY,
                                                (id == MouseEvent.MOUSE_CLICKED) ? 1 : 0, false, button));
                    return true;
                } catch (Exception e) {
                    logger.error("postMouseEvent failed: " + e);
                }
            }
        }
        return false;""", """        Component focusOwner = KeyboardFocusManager.getCurrentKeyboardFocusManager().getGlobalFocusOwner();
        if (focusOwner == null) {
            return false;
        }
        EventQueue eq = BDToolkit.getEventQueue(focusOwner);
        if (eq == null) {
            return false;
        }
        final Component focus = focusOwner;
        final int x = mouseX, y = mouseY, modifiers = mouseMask;
        final long when = System.currentTimeMillis();
        final int eventId = id, eventButton = button;
        eq.postEvent(new InvocationEvent(Toolkit.getDefaultToolkit(), new Runnable() {
            public void run() {
                if (eventId == MouseEvent.MOUSE_PRESSED && !touchTreeDumped) {
                    touchTreeDumped = true;
                    dumpTouchTree(focus);
                }
                // Resolve the target in the Xlet's event queue. The wire coordinates
                // are in the root graphics plane, not relative to keyboard focus.
                Component root = focus;
                while (root.getParent() != null) {
                    root = root.getParent();
                }
                Component target = root instanceof Container
                        ? ((Container) root).findComponentAt(x, y) : null;
                long mask = eventId == MouseEvent.MOUSE_MOVED
                        ? AWTEvent.MOUSE_MOTION_EVENT_MASK : AWTEvent.MOUSE_EVENT_MASK;
                while (target != null && target != root) {
                    boolean listening = eventId == MouseEvent.MOUSE_MOVED
                            ? target.getMouseMotionListeners().length != 0
                            : target.getMouseListeners().length != 0;
                    if (listening || (target.eventMask & mask) != 0) {
                        int localX = x, localY = y;
                        for (Component c = target; c != root; c = c.getParent()) {
                            localX -= c.getX();
                            localY -= c.getY();
                        }
                        target.dispatchEvent(new MouseEvent(target, eventId, when, modifiers, localX, localY,
                                eventId == MouseEvent.MOUSE_CLICKED ? 1 : 0, false, eventButton));
                        return;
                    }
                    target = target.getParent();
                }
            }
        }));
        return true;""")
replace(java + "Libbluray.java", """                if ((param & 0x40000000) != 0) {
                    result = java.awt.BDJHelper.postMouseEvent(MouseEvent.MOUSE_CLICKED) || result;
                }
                if ((param & 0x20000000) != 0) {
                    result = java.awt.BDJHelper.postMouseEvent(MouseEvent.MOUSE_RELEASED) || result;
                }""", """                if ((param & 0x20000000) != 0) {
                    result = java.awt.BDJHelper.postMouseEvent(MouseEvent.MOUSE_RELEASED) || result;
                }
                if ((param & 0x40000000) != 0) {
                    result = java.awt.BDJHelper.postMouseEvent(MouseEvent.MOUSE_CLICKED) || result;
                }""")


replace("src/libbluray/bdj/java/java/awt/BDJHelper.java",
        "    private static final Logger logger", """    private static boolean touchTreeDumped;

    private static void dumpTouchTree(Component focus) {
        Component root = focus;
        while (root.getParent() != null) {
            root = root.getParent();
        }
        StringBuffer tree = new StringBuffer("ETHER_BDJ_TOUCH_TREE ");
        appendTouchTree(tree, root, focus, 0, 0, 0, 32);
        tree.append('\\n');
        byte[] line = tree.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8);
        System.err.write(line, 0, line.length);
        System.err.flush();
    }

    private static int appendTouchTree(StringBuffer tree, Component component, Component focus,
            int depth, int x, int y, int remaining) {
        if (remaining == 0 || depth > 12 || tree.length() > 6000) {
            return 0;
        }
        if (depth != 0) {
            x += component.getX();
            y += component.getY();
        }
        String name = component.getClass().getName();
        tree.append(depth).append(':').append(name.substring(0, Math.min(name.length(), 120)));
        tree.append('(').append(x).append(',').append(y).append(',')
            .append(component.getWidth()).append(',').append(component.getHeight()).append(')');
        if (component == focus) tree.append(" focus-owner");
        if (component.isVisible()) tree.append(" visible");
        if (component.isFocusable()) tree.append(" focusable");
        if (component instanceof org.havi.ui.HNavigable) tree.append(" HNavigable");
        if (component instanceof org.havi.ui.HActionable) tree.append(" HActionable");
        tree.append("; ");
        remaining--;
        if (component instanceof Container) {
            Container parent = (Container) component;
            for (int i = 0; i < parent.getComponentCount() && remaining > 0; i++) {
                remaining = appendTouchTree(tree, parent.getComponent(i), focus,
                        depth + 1, x, y, remaining);
            }
        }
        return remaining;
    }

    private static final Logger logger""")
