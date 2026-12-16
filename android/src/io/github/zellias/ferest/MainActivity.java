package io.github.zellias.ferest;

import android.Manifest;
import android.app.Activity;
import android.app.DownloadManager;
import android.app.PendingIntent;
import android.content.ClipData;
import android.content.Context;
import android.database.Cursor;
import android.provider.OpenableColumns;
import android.util.Base64;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.content.pm.PackageInstaller;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.util.Log;
import android.view.WindowInsets;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.FrameLayout;

import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.UUID;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;

/** Shows the same page as the desktop app. */
public class MainActivity extends Activity implements FerestService.Screen {
    private static final String INSTALLED = "io.github.zellias.ferest.INSTALL";
    private static final int PICK = 1;

    private WebView web;
    private ValueCallback<Uri[]> picking;
    private String shown;

    @Override protected void onCreate(Bundle state) {
        super.onCreate(state);
        web = new WebView(this);
        WebSettings s = web.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setAllowFileAccess(false);
        web.setWebViewClient(new WebViewClient() {
            // Only our own page opens here; links such as the icon credit go to the browser.
            @Override public boolean shouldOverrideUrlLoading(WebView view, android.webkit.WebResourceRequest request) {
                if ("127.0.0.1".equals(request.getUrl().getHost())) return false;
                startActivity(new Intent(Intent.ACTION_VIEW, request.getUrl()));
                return true;
            }
        });
        web.setWebChromeClient(new WebChromeClient() {
            @Override public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback, FileChooserParams params) {
                if (picking != null) picking.onReceiveValue(null);
                picking = callback;
                Intent pick = new Intent(Intent.ACTION_OPEN_DOCUMENT)
                        .addCategory(Intent.CATEGORY_OPENABLE).setType("*/*")
                        .putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
                startActivityForResult(pick, PICK);
                return true;
            }
        });

        // Keep the page clear of the status bar, navigation bar and keyboard.
        FrameLayout frame = new FrameLayout(this);
        frame.addView(web);
        frame.setOnApplyWindowInsetsListener((v, insets) -> {
            android.graphics.Insets i = insets.getInsets(WindowInsets.Type.systemBars() | WindowInsets.Type.ime());
            v.setPadding(i.left, i.top, i.right, i.bottom);
            return WindowInsets.CONSUMED;
        });
        setContentView(frame);

        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 0);
        }
        // Reopening from the recent apps list must not queue the same files again.
        if (state == null && (getIntent().getFlags() & Intent.FLAG_ACTIVITY_LAUNCHED_FROM_HISTORY) == 0) share(getIntent());
    }

    /** "Share" from another app: copy what was shared, then queue it for sending. */
    private void share(Intent intent) {
        String action = intent.getAction();
        if (!Intent.ACTION_SEND.equals(action) && !Intent.ACTION_SEND_MULTIPLE.equals(action)) return;
        List<Uri> uris = new ArrayList<>();
        ClipData clip = intent.getClipData();
        if (clip != null) {
            for (int i = 0; i < clip.getItemCount(); i++) {
                if (clip.getItemAt(i).getUri() != null) uris.add(clip.getItemAt(i).getUri());
            }
        }
        Uri one = intent.getParcelableExtra(Intent.EXTRA_STREAM);
        if (uris.isEmpty() && one != null) uris.add(one);
        CharSequence text = intent.getCharSequenceExtra(Intent.EXTRA_TEXT);
        if (uris.isEmpty()) {
            if (text != null && text.length() <= 20000) {
                FerestService.tell("SHARETEXT " + Base64.encodeToString(text.toString().getBytes(StandardCharsets.UTF_8), Base64.NO_WRAP));
            }
            return;
        }
        Context app = getApplicationContext();
        new Thread(() -> {
            for (Uri uri : uris) {
                // Only content that another app hands over, never a path into our own files.
                if (!"content".equals(uri.getScheme())) continue;
                File folder = new File(app.getCacheDir(), "share/" + UUID.randomUUID());
                File copy = new File(folder, displayName(app, uri));
                folder.mkdirs();
                try (InputStream in = app.getContentResolver().openInputStream(uri);
                     OutputStream out = new FileOutputStream(copy)) {
                    byte[] buffer = new byte[65536];
                    for (int n; (n = in.read(buffer)) > 0; ) out.write(buffer, 0, n);
                } catch (IOException | SecurityException e) {
                    Log.w("Ferest", "cannot read shared file", e);
                    continue;
                }
                FerestService.tell("SHARE " + copy.getAbsolutePath());
            }
        }).start();
    }

    private static String displayName(Context app, Uri uri) {
        String name = null;
        try (Cursor c = app.getContentResolver().query(uri, new String[]{OpenableColumns.DISPLAY_NAME}, null, null, null)) {
            if (c != null && c.moveToFirst()) name = c.getString(0);
        } catch (RuntimeException e) {
            Log.w("Ferest", e);
        }
        if (name == null) name = uri.getLastPathSegment();
        name = name == null ? "" : name.replaceAll("[/\\\\\\p{Cntrl}]", "_");
        return name.isEmpty() || name.equals(".") || name.equals("..") ? "file" : name;
    }

    @Override protected void onStart() {
        super.onStart();
        FerestService.screen = this;
        startForegroundService(new Intent(this, FerestService.class));
        if (FerestService.url != null) show(FerestService.url);
    }

    @Override protected void onResume() {
        super.onResume();
        FerestService.visible = true;
        getSystemService(android.app.NotificationManager.class).cancel(2);
    }

    @Override protected void onPause() {
        FerestService.visible = false;
        super.onPause();
    }

    @Override protected void onDestroy() {
        if (FerestService.screen == this) FerestService.screen = null;
        super.onDestroy();
    }

    @Override public void onBackPressed() {
        moveTaskToBack(true); // stay reachable by other devices
    }

    @Override protected void onActivityResult(int request, int result, Intent data) {
        if (request != PICK || picking == null) return;
        Uri[] files = null;
        if (result == RESULT_OK && data != null) {
            if (data.getClipData() != null) {
                files = new Uri[data.getClipData().getItemCount()];
                for (int i = 0; i < files.length; i++) files[i] = data.getClipData().getItemAt(i).getUri();
            } else if (data.getData() != null) {
                files = new Uri[]{data.getData()};
            }
        }
        picking.onReceiveValue(files);
        picking = null;
    }

    @Override public void show(String url) {
        if (!url.equals(shown)) {
            shown = url;
            web.loadUrl(url);
        }
    }

    @Override public void openDownloads() {
        try {
            startActivity(new Intent(DownloadManager.ACTION_VIEW_DOWNLOADS));
        } catch (ActivityNotFoundException e) {
            Log.w("Ferest", e);
        }
    }

    @Override public void openLink(String link) {
        if (!link.startsWith("http://") && !link.startsWith("https://")) return;
        try {
            startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(link)));
        } catch (ActivityNotFoundException e) {
            Log.w("Ferest", e);
        }
    }

    @Override public void quit() {
        finishAndRemoveTask();
    }

    /** Hands a verified download to Android, which asks the user before installing it. */
    @Override public void install(File apk) {
        if (!getPackageManager().canRequestPackageInstalls()) {
            startActivity(new Intent(android.provider.Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.parse("package:" + getPackageName())));
            return;
        }
        PackageInstaller installer = getPackageManager().getPackageInstaller();
        try {
            int id = installer.createSession(new PackageInstaller.SessionParams(PackageInstaller.SessionParams.MODE_FULL_INSTALL));
            try (PackageInstaller.Session session = installer.openSession(id)) {
                try (InputStream in = new FileInputStream(apk); OutputStream out = session.openWrite("ferest", 0, apk.length())) {
                    byte[] buffer = new byte[65536];
                    for (int n; (n = in.read(buffer)) > 0; ) out.write(buffer, 0, n);
                    session.fsync(out);
                }
                PendingIntent answer = PendingIntent.getActivity(this, id,
                        new Intent(this, MainActivity.class).setAction(INSTALLED),
                        PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_MUTABLE);
                session.commit(answer.getIntentSender());
            }
        } catch (IOException e) {
            Log.e("Ferest", "install failed", e);
        }
    }

    @Override protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        share(intent);
        if (INSTALLED.equals(intent.getAction())
                && intent.getIntExtra(PackageInstaller.EXTRA_STATUS, -1) == PackageInstaller.STATUS_PENDING_USER_ACTION) {
            startActivity((Intent) intent.getParcelableExtra(Intent.EXTRA_INTENT));
        }
    }
}
