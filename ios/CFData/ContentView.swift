import SwiftUI
import WebKit
import Darwin

/// 内嵌 Go 后端（internal/iosbridge）：CFStart 启动本地 Web 服务，WKWebView 再加载它。
private let backendAddr = "127.0.0.1:13335"
private let backendURL = URL(string: "http://127.0.0.1:13335/simple")!

final class BackendModel: ObservableObject {
    enum State {
        case starting
        case running
        case failed(String)
    }

    @Published var state: State = .starting
    private var started = false

    /// 把运行目录设到 Documents（可写），启动 Go 后端；先 chdir 再启动。
    func ensureStarted() {
        if started { return }
        started = true
        let docs = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first?.path
            ?? NSTemporaryDirectory()
        let dirPtr = strdup(docs)
        let addrPtr = strdup(backendAddr)
        let result = CFStart(dirPtr, addrPtr)
        free(dirPtr)
        free(addrPtr)
        let text = result.map { String(cString: $0) } ?? "ERR: null"
        if let p = result { CFFree(p) }
        if text == "OK" || text.contains("已在运行") {
            state = .running
        } else {
            state = .failed(text)
        }
    }
}

struct ContentView: View {
    @StateObject private var model = BackendModel()

    var body: some View {
        Group {
            switch model.state {
            case .starting:
                ProgressView("正在启动 CFData 后端…")
            case .running:
                WebView(url: backendURL)
            case .failed(let message):
                VStack(spacing: 12) {
                    Text("后端启动失败").font(.headline)
                    Text(message)
                        .font(.footnote)
                        .foregroundColor(.red)
                        .multilineTextAlignment(.center)
                        .padding(.horizontal, 24)
                }
            }
        }
        .onAppear { model.ensureStarted() }
    }
}

struct WebView: UIViewRepresentable {
    let url: URL

    func makeUIView(context: Context) -> WKWebView {
        let config = WKWebViewConfiguration()
        config.allowsInlineMediaPlayback = true
        let view = WKWebView(frame: .zero, configuration: config)
        view.allowsBackForwardNavigationGestures = true
        view.scrollView.contentInsetAdjustmentBehavior = .never
        view.load(URLRequest(url: url))
        return view
    }

    func updateUIView(_ uiView: WKWebView, context: Context) {}
}
