package io.github.zellias.ferest;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.media.MediaScannerConnection;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;
import android.net.wifi.WifiManager;
import android.os.Build;
import android.os.Environment;
import android.os.Handler;
import android.os.IBinder;
import android.os.Looper;
import android.util.Log;

import java.io.BufferedReader;
import java.io.File;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.InterfaceAddress;
import java.net.NetworkInterface;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Collections;
import java.util.Map;

/** Runs the Ferest program and keeps it alive while the user is in other apps. */
public class FerestService extends Service {
    interface Screen {
        void show(String url);
        void install(File apk);
        void openDownloads();
        void openLink(String link);
        void quit();
    }

    static String url;
    static Screen screen;
    static boolean visible; // the page is on screen, so no notification is needed
    private static FerestService running;
    private static final List<String> waiting = new ArrayList<>(); // lines for a program not started yet

    /** Sends a line to the program, now or as soon as it has started. */
    static synchronized void tell(String line) {
        if (running == null) waiting.add(line);
        else running.send(line);
    }

    private final Handler main = new Handler(Looper.getMainLooper());
    private Process process;
    private WifiManager.MulticastLock multicast;
    private ConnectivityManager connectivity;
    private ConnectivityManager.NetworkCallback watcher;
    private String dns = "";

    @Override public IBinder onBind(Intent intent) { return null; }

    @Override public void onCreate() {
        super.onCreate();
        NotificationManager nm = getSystemService(NotificationManager.class);
        nm.createNotificationChannel(new NotificationChannel("run", "فرست روشن است", NotificationManager.IMPORTANCE_LOW));
        nm.createNotificationChannel(new NotificationChannel("ask", "درخواست اتصال", NotificationManager.IMPORTANCE_HIGH));
        startForeground(1, note("run", "فرست روشن است", "دستگاه‌های شبکه شما را می‌بینند"),
                ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE);

        // Without this lock Android drops the discovery messages of other computers.
        multicast = getSystemService(WifiManager.class).createMulticastLock("ferest");
        multicast.acquire();

        connectivity = getSystemService(ConnectivityManager.class);
        LinkProperties link = connectivity.getLinkProperties(connectivity.getActiveNetwork());
        if (link != null) dns = firstDns(link);
        forgetOldShares(new File(getCacheDir(), "share"));
        start();
        // Files received by earlier versions were saved but never listed.
        new Thread(() -> scan(downloads())).start();

        watcher = new ConnectivityManager.NetworkCallback() {
            @Override public void onLinkPropertiesChanged(Network n, LinkProperties p) {
                dns = firstDns(p);
                send("NET " + networks());
                send("DNS " + dns);
            }
            @Override public void onLost(Network n) { send("NET " + networks()); }
        };
        connectivity.registerDefaultNetworkCallback(watcher);
    }

    private Notification note(String channel, String title, String text) {
        PendingIntent open = PendingIntent.getActivity(this, 0,
                new Intent(this, MainActivity.class), PendingIntent.FLAG_IMMUTABLE);
        return new Notification.Builder(this, channel)
                .setSmallIcon(android.R.drawable.stat_sys_upload_done)
                .setContentTitle(title).setContentText(text)
                .setContentIntent(open).setAutoCancel(true).build();
    }

    private static String firstDns(LinkProperties link) {
        for (InetAddress a : link.getDnsServers()) return a.getHostAddress().split("%")[0];
        return "";
    }

    /** Wi-Fi, hotspot and cable networks only: mobile data and VPNs are not "the local network". */
    private static String networks() {
        StringBuilder out = new StringBuilder();
        try {
            for (NetworkInterface i : Collections.list(NetworkInterface.getNetworkInterfaces())) {
                if (!i.isUp() || i.isLoopback() || i.isPointToPoint()
                        || !i.getName().matches("(wlan|swlan|ap|eth|rndis|usb).*")) continue;
                for (InterfaceAddress a : i.getInterfaceAddresses()) {
                    if (a.getAddress().getAddress().length != 4) continue;
                    if (out.length() > 0) out.append(',');
                    out.append(a.getAddress().getHostAddress()).append('/').append(a.getNetworkPrefixLength());
                }
            }
        } catch (IOException e) {
            Log.w("Ferest", e);
        }
        return out.toString();
    }

    /** Copies made for "Share" are only needed until they are sent. */
    private static void forgetOldShares(File file) {
        File[] inside = file.listFiles();
        if (inside != null) for (File f : inside) forgetOldShares(f);
        if (file.lastModified() < System.currentTimeMillis() - 24 * 3600_000L) file.delete();
    }

    private static File downloads() {
        return new File(Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS), "Ferest");
    }

    /** Adds a file, or everything in a folder, to the system's file list so file apps show it. */
    private void scan(File file) {
        File[] inside = file.listFiles();
        if (inside != null) {
            for (File f : inside) if (!f.getName().startsWith(".")) scan(f);
        } else if (file.isFile()) {
            MediaScannerConnection.scanFile(getApplicationContext(), new String[]{file.getAbsolutePath()}, null, null);
        }
    }

    private void start() {
        File downloads = downloads();
        ProcessBuilder b = new ProcessBuilder(getApplicationInfo().nativeLibraryDir + "/libferest.so");
        Map<String, String> env = b.environment();
        env.put("HOME", getFilesDir().getAbsolutePath());
        env.put("TMPDIR", getCacheDir().getAbsolutePath());
        env.put("FEREST_NAME", Build.MODEL);
        env.put("FEREST_DIR", downloads.getAbsolutePath());
        env.put("FEREST_NET", networks());
        env.put("FEREST_DNS", dns);
        b.redirectErrorStream(true);
        try {
            process = b.start();
        } catch (IOException e) {
            Log.e("Ferest", "cannot start", e);
            stopSelf();
            return;
        }
        final Process started = process;
        synchronized (FerestService.class) {
            running = this;
            for (String line : waiting) send(line);
            waiting.clear();
        }
        new Thread(() -> {
            try (BufferedReader r = new BufferedReader(new InputStreamReader(started.getInputStream(), StandardCharsets.UTF_8))) {
                for (String line; (line = r.readLine()) != null; ) handle(line);
            } catch (IOException e) {
                Log.w("Ferest", e);
            }
            // The program ended: the user pressed quit.
            main.post(() -> {
                url = null;
                if (screen != null) screen.quit();
                stopSelf();
            });
        }).start();
    }

    private void handle(String line) {
        main.post(() -> {
            if (line.startsWith("SAVED ")) {
                scan(new File(line.substring(6)));
            } else if (line.startsWith("URL ")) {
                url = line.substring(4);
                if (screen != null) screen.show(url);
            } else if (line.equals("ATTENTION")) {
                if (visible) return;
                getSystemService(NotificationManager.class).notify(2, note("ask", "درخواست اتصال", "برای قبول یا رد، فرست را باز کنید"));
            } else if (line.startsWith("LINK ") && screen != null) {
                screen.openLink(line.substring(5));
            } else if (line.startsWith("INSTALL ") && screen != null) {
                screen.install(new File(line.substring(8)));
            } else if (line.equals("OPEN") && screen != null) {
                screen.openDownloads();
            } else {
                Log.i("Ferest", line.replaceAll("#[0-9a-f]+", "#…"));
            }
        });
    }

    private synchronized void send(String line) {
        if (process == null) return;
        try {
            OutputStream out = process.getOutputStream();
            out.write((line + "\n").getBytes(StandardCharsets.UTF_8));
            out.flush();
        } catch (IOException e) {
            Log.w("Ferest", e);
        }
    }

    @Override public void onDestroy() {
        if (watcher != null) connectivity.unregisterNetworkCallback(watcher);
        if (process != null) process.destroy();
        if (multicast != null && multicast.isHeld()) multicast.release();
        url = null;
        synchronized (FerestService.class) { running = null; }
        super.onDestroy();
    }
}
