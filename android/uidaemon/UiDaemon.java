package io.cloudlatch;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
import android.graphics.Rect;
import android.os.HandlerThread;
import android.os.Looper;
import android.view.accessibility.AccessibilityNodeInfo;

import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.io.PrintStream;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Lightweight on-demand UI tree daemon launched via app_process (zero APK, zero Accessibility toggle).
 * Connects UiAutomation once, serves DUMP commands in ~50ms from memory, and self-exits after 10m idle.
 */
public final class UiDaemon {
    private static final long IDLE_TIMEOUT_MS = 10L * 60L * 1000L;
    private static final String END_MARKER = "__CL_UI_END__";

    public static void main(String[] args) {
        final AtomicLong lastUsed = new AtomicLong(System.currentTimeMillis());
        UiAutomation uiAutomation = null;
        HandlerThread handlerThread = null;
        try {
            Looper.prepareMainLooper();
            handlerThread = new HandlerThread("cl-ui-daemon");
            handlerThread.start();

            Class<?> connCls = Class.forName("android.app.UiAutomationConnection");
            Object conn = connCls.getDeclaredConstructor().newInstance();
            Class<?> iConnCls = Class.forName("android.app.IUiAutomationConnection");
            Constructor<UiAutomation> ctor = UiAutomation.class.getDeclaredConstructor(Looper.class, iConnCls);
            ctor.setAccessible(true);
            uiAutomation = ctor.newInstance(handlerThread.getLooper(), conn);

            // Connect with FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES (1) if available, else connect()
            boolean connected = false;
            try {
                Method m = UiAutomation.class.getDeclaredMethod("connect", int.class);
                m.setAccessible(true);
                m.invoke(uiAutomation, 1);
                connected = true;
            } catch (Throwable ignored) {
            }
            if (!connected) {
                Method m = UiAutomation.class.getDeclaredMethod("connect");
                m.setAccessible(true);
                m.invoke(uiAutomation);
            }

            try {
                AccessibilityServiceInfo info = uiAutomation.getServiceInfo();
                if (info != null) {
                    info.flags |= AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                            | AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;
                    uiAutomation.setServiceInfo(info);
                }
            } catch (Throwable ignored) {
            }

            final UiAutomation finalUI = uiAutomation;
            Thread watchdog = new Thread(() -> {
                while (true) {
                    try {
                        Thread.sleep(15000);
                    } catch (InterruptedException e) {
                        return;
                    }
                    if (System.currentTimeMillis() - lastUsed.get() >= IDLE_TIMEOUT_MS) {
                        safeDisconnect(finalUI);
                        System.exit(0);
                    }
                }
            }, "cl-ui-watchdog");
            watchdog.setDaemon(true);
            watchdog.start();

            PrintStream out = System.out;
            out.println("__CL_UI_READY__");
            out.flush();

            BufferedReader in = new BufferedReader(new InputStreamReader(System.in, "UTF-8"));
            String line;
            while ((line = in.readLine()) != null) {
                line = line.trim();
                if (line.isEmpty()) continue;
                lastUsed.set(System.currentTimeMillis());
                if ("QUIT".equals(line)) {
                    break;
                }
                if (line.startsWith("DUMP")) {
                    int limit = 120;
                    String[] parts = line.split("\\s+");
                    if (parts.length >= 2) {
                        try {
                            limit = Math.max(10, Math.min(300, Integer.parseInt(parts[1])));
                        } catch (NumberFormatException ignored) {
                        }
                    }
                    out.println(dumpJSON(uiAutomation, limit));
                    out.println(END_MARKER);
                    out.flush();
                }
            }
        } catch (Throwable t) {
            System.err.println("UiDaemon error: " + t);
            t.printStackTrace(System.err);
            System.exit(1);
        } finally {
            safeDisconnect(uiAutomation);
            if (handlerThread != null) {
                handlerThread.quitSafely();
            }
        }
        System.exit(0);
    }

    private static void safeDisconnect(UiAutomation ui) {
        if (ui == null) return;
        try {
            Method m = UiAutomation.class.getDeclaredMethod("disconnect");
            m.setAccessible(true);
            m.invoke(ui);
        } catch (Throwable ignored) {
        }
    }

    private static String dumpJSON(UiAutomation ui, int limit) {
        AccessibilityNodeInfo root = null;
        try {
            root = ui.getRootInActiveWindow();
        } catch (Throwable ignored) {
        }
        if (root == null) {
            return "[]";
        }
        List<String> items = new ArrayList<>();
        Rect rect = new Rect();
        try {
            collect(root, rect, items, limit);
        } finally {
            try {
                root.recycle();
            } catch (Throwable ignored) {
            }
        }
        StringBuilder sb = new StringBuilder();
        sb.append('[');
        for (int i = 0; i < items.size(); i++) {
            if (i > 0) sb.append(',');
            sb.append(items.get(i));
        }
        sb.append(']');
        return sb.toString();
    }

    private static void collect(AccessibilityNodeInfo node, Rect rect, List<String> out, int limit) {
        if (node == null || out.size() >= limit) return;
        if (!node.isVisibleToUser()) return;

        CharSequence textCs = node.getText();
        CharSequence descCs = node.getContentDescription();
        String text = textCs != null ? textCs.toString().trim() : "";
        String desc = descCs != null ? descCs.toString().trim() : "";
        boolean clickable = node.isClickable();

        if (!text.isEmpty() || !desc.isEmpty() || clickable) {
            node.getBoundsInScreen(rect);
            if (rect.right > rect.left && rect.bottom > rect.top) {
                String resId = node.getViewIdResourceName();
                if (resId != null) {
                    int slash = resId.lastIndexOf('/');
                    if (slash >= 0) resId = resId.substring(slash + 1);
                } else {
                    resId = "";
                }
                int cx = (rect.left + rect.right) / 2;
                int cy = (rect.top + rect.bottom) / 2;
                StringBuilder item = new StringBuilder(96);
                item.append('{');
                boolean first = true;
                if (!text.isEmpty()) {
                    item.append("\"text\":\"").append(esc(text)).append('"');
                    first = false;
                }
                if (!desc.isEmpty()) {
                    if (!first) item.append(',');
                    item.append("\"desc\":\"").append(esc(desc)).append('"');
                    first = false;
                }
                if (!resId.isEmpty()) {
                    if (!first) item.append(',');
                    item.append("\"id\":\"").append(esc(resId)).append('"');
                    first = false;
                }
                if (clickable) {
                    if (!first) item.append(',');
                    item.append("\"clickable\":true");
                    first = false;
                }
                if (!first) item.append(',');
                item.append("\"cx\":").append(cx)
                    .append(",\"cy\":").append(cy)
                    .append(",\"bounds\":\"[").append(rect.left).append(',').append(rect.top)
                    .append("][").append(rect.right).append(',').append(rect.bottom).append("]\"}");
                out.add(item.toString());
            }
        }

        int count = node.getChildCount();
        for (int i = 0; i < count && out.size() < limit; i++) {
            AccessibilityNodeInfo child = node.getChild(i);
            if (child != null) {
                try {
                    collect(child, rect, out, limit);
                } finally {
                    try {
                        child.recycle();
                    } catch (Throwable ignored) {
                    }
                }
            }
        }
    }

    private static String esc(String s) {
        StringBuilder sb = new StringBuilder(s.length() + 8);
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"': sb.append("\\\""); break;
                case '\\': sb.append("\\\\"); break;
                case '\n': sb.append("\\n"); break;
                case '\r': sb.append("\\r"); break;
                case '\t': sb.append("\\t"); break;
                default:
                    if (c < 0x20) sb.append(' ');
                    else sb.append(c);
            }
        }
        return sb.toString();
    }
}
