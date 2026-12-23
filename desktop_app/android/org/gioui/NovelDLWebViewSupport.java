package org.gioui;

import android.app.Activity;
import android.app.Fragment;
import android.app.FragmentManager;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.net.Uri;
import android.os.Build;
import android.view.View;
import android.view.ViewGroup;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebSettings;
import android.webkit.WebView;

public final class NovelDLWebViewSupport {
    private static final int MAX_FOCUS_ATTEMPTS = 32;
    private static final long FOCUS_RETRY_DELAY_MS = 250;

    private NovelDLWebViewSupport() {}

    public static void focusWebViewWhenReady(View root) {
        focusWebViewWhenReady(root, MAX_FOCUS_ATTEMPTS);
    }

    private static void focusWebViewWhenReady(final View root, final int attemptsLeft) {
        View activityRoot = root.getRootView();
        WebView webView = findWebView(activityRoot);
        if (webView == null && activityRoot != root) {
            webView = findWebView(root);
        }
        if (webView != null) {
            WebSettings settings = webView.getSettings();
            settings.setJavaScriptEnabled(true);
            settings.setDomStorageEnabled(true);
            settings.setDatabaseEnabled(true);
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.LOLLIPOP) {
                settings.setMixedContentMode(WebSettings.MIXED_CONTENT_COMPATIBILITY_MODE);
            }
            webView.setFocusable(true);
            webView.setFocusableInTouchMode(true);
            if (webView.requestFocus() || attemptsLeft <= 0) {
                if (root.getContext() instanceof Activity) {
                    installFileChooser(webView, (Activity) root.getContext());
                }
                return;
            }
        }
        if (attemptsLeft <= 0) {
            return;
        }
        root.postDelayed(new Runnable() {
            @Override
            public void run() {
                focusWebViewWhenReady(root, attemptsLeft - 1);
            }
        }, FOCUS_RETRY_DELAY_MS);
    }

    // GioActivity is final. A headless fragment receives the system picker
    // result without changing Gio or requesting storage permissions.
    public static final class CachePicker extends Fragment {
        private static final int PICK_CACHE = 1;
        private ValueCallback<Uri[]> pending;

        void open(ValueCallback<Uri[]> callback) {
            finish(null);
            pending = callback;
            Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
            intent.addCategory(Intent.CATEGORY_OPENABLE);
            // Document providers disagree on the MIME type for .novel.gz.
            intent.setType("*/*");
            try {
                startActivityForResult(intent, PICK_CACHE);
            } catch (ActivityNotFoundException e) {
                finish(null);
            }
        }

        private void finish(Uri uri) {
            ValueCallback<Uri[]> callback = pending;
            pending = null;
            if (callback != null) {
                callback.onReceiveValue(uri == null ? null : new Uri[]{uri});
            }
        }

        @Override public void onActivityResult(int requestCode, int resultCode, Intent data) {
            if (requestCode == PICK_CACHE) {
                Uri uri = resultCode == Activity.RESULT_OK && data != null ? data.getData() : null;
                finish(uri != null && "content".equals(uri.getScheme()) ? uri : null);
            }
        }

        @Override public void onDestroy() {
            finish(null);
            super.onDestroy();
        }
    }

    private static void installFileChooser(WebView view, final Activity activity) {
        final WebChromeClient previous = Build.VERSION.SDK_INT >= 26 ? view.getWebChromeClient() : null;
        view.setWebChromeClient(new WebChromeClient() {
            @Override public void onReceivedTitle(WebView view, String title) {
                if (previous != null) previous.onReceivedTitle(view, title);
            }

            @Override public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback,
                                                       FileChooserParams params) {
                FragmentManager manager = activity.getFragmentManager();
                CachePicker picker = (CachePicker) manager.findFragmentByTag("novel-cache");
                if (picker == null) {
                    picker = new CachePicker();
                    manager.beginTransaction().add(picker, "novel-cache").commit();
                    manager.executePendingTransactions();
                }
                picker.open(callback);
                return true;
            }
        });
    }

    private static WebView findWebView(View view) {
        if (view instanceof WebView) {
            return (WebView) view;
        }
        if (!(view instanceof ViewGroup)) {
            return null;
        }
        ViewGroup group = (ViewGroup) view;
        for (int index = 0; index < group.getChildCount(); index++) {
            WebView match = findWebView(group.getChildAt(index));
            if (match != null) {
                return match;
            }
        }
        return null;
    }
}
