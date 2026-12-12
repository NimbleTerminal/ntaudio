// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AppKit
import Foundation
import WebKit

@main
final class WebKitRunner: NSObject, NSApplicationDelegate, WKNavigationDelegate {
    private var window: NSWindow!
    private var webView: WKWebView!
    private var targetURL: URL!
    private var jsBody: String!
    private var navDone = false

    static func main() {
        let args = CommandLine.arguments
        guard args.count >= 3, let url = URL(string: args[1]) else {
            fputs("usage: webkit_runner <url> <async-js-expr>\n", stderr)
            exit(2)
        }
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        let runner = WebKitRunner()
        runner.targetURL = url
        runner.jsBody = args[2]
        app.delegate = runner
        app.run()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        let cfg = WKWebViewConfiguration()
        cfg.mediaTypesRequiringUserActionForPlayback = []

        window = NSWindow(
            contentRect: NSRect(x: -2000, y: -2000, width: 800, height: 600),
            styleMask: [.borderless],
            backing: .buffered,
            defer: false
        )
        webView = WKWebView(frame: window.contentView!.bounds, configuration: cfg)
        webView.navigationDelegate = self
        window.contentView = webView
        window.orderBack(nil)

        webView.load(URLRequest(url: targetURL))

        DispatchQueue.main.asyncAfter(deadline: .now() + .seconds(20)) {
            fputs("WebKitRunner timeout loading \(self.targetURL.absoluteString)\n", stderr)
            exit(1)
        }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        fputs("WebKit provisional nav error: \(error)\n", stderr)
        exit(1)
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        guard !navDone else { return }
        navDone = true
        let wrapped = "return await (\(jsBody!));"
        webView.callAsyncJavaScript(wrapped, arguments: [:], in: nil, in: .page) { result in
            switch result {
            case .success(let val):
                if let dict = val as? [String: Any],
                   let data = try? JSONSerialization.data(withJSONObject: dict) {
                    FileHandle.standardOutput.write(data)
                    FileHandle.standardOutput.write(Data("\n".utf8))
                    exit(0)
                } else {
                    fputs("Unexpected WebKit result: \(String(describing: val))\n", stderr)
                    exit(1)
                }
            case .failure(let err):
                fputs("WebKit JS error: \(err)\n", stderr)
                exit(1)
            }
        }
    }
}
