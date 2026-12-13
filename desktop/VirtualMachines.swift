import Cocoa
import CryptoKit
import SwiftUI
import WebKit

// No WKScriptMessageHandler action forwards requests to this interface.
struct LocalVM: Identifiable, Decodable {
    let id, name, revision, state, issue: String
    let isDefault, current, running, automatic: Bool
    let cpus, memory: Int

    var title: String {
        if isDefault { return CageLanguage.text("默认环境") }
        return name.isEmpty ? CageLanguage.text("当前配置") : name
    }
    var label: String { "\(title) · \(id.prefix(8))" }
}

struct VMReply: Decodable {
    let rows: [LocalVM]?
    let config, issue: String?
}

enum VMHelper {
    static var enabled: Bool { !CageProfile.clientOnly && !CageProfile.intelMacTest }

    // Localhost cookies have no port boundary. Keep a persistent WebKit
    // store per independent profile, preserving the original default store.
    static func dataStore() -> WKWebsiteDataStore {
        let file = CageProfile.configURL()
        let directory = file.deletingLastPathComponent().resolvingSymlinksInPath()
        let home = FileManager.default.homeDirectoryForCurrentUser
        if !enabled || directory.path == home.appendingPathComponent(".claude-cage").resolvingSymlinksInPath().path && file.lastPathComponent == "config.json" {
            return .default()
        }
        let hash = SHA256.hash(data: Data(directory.appendingPathComponent(file.lastPathComponent).path.utf8))
        let uuid = hash.withUnsafeBytes { UUID(uuid: $0.loadUnaligned(as: uuid_t.self)) }
        return WKWebsiteDataStore(forIdentifier: uuid)
    }

    static func run(_ request: [String: String]) throws -> VMReply {
        guard enabled, let exe = Bundle.main.url(forResource: "cage", withExtension: nil) else { throw CocoaError(.fileNoSuchFile) }
        let process = Process(), input = Pipe(), output = Pipe()
        process.executableURL = exe
        process.arguments = ["desktop", "--vm"]
        var env = CageProfile.relaunchEnvironment()
        env["HOME"] = FileManager.default.homeDirectoryForCurrentUser.path
        env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
        process.environment = env
        process.standardInput = input
        process.standardOutput = output
        process.standardError = FileHandle.nullDevice
        let data = try JSONEncoder().encode(request)
        guard data.count < 16384 else { throw CocoaError(.fileWriteUnknown) }
        try process.run()
        let timeout = DispatchWorkItem { if process.isRunning { process.terminate() } }
        let long = ["start", "restart", "stop"].contains(request["action"] ?? "")
        DispatchQueue.global().asyncAfter(deadline: .now() + (long ? 1860 : 45), execute: timeout)
        defer { timeout.cancel() }
        try input.fileHandleForWriting.write(contentsOf: data)
        try input.fileHandleForWriting.close()
        let reply = output.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        guard process.terminationStatus == 0 else { throw CocoaError(.fileReadUnknown) }
        return try JSONDecoder().decode(VMReply.self, from: reply)
    }

    // Revalidate the directory identity in the new process before any other
    // helper runs. If Launch Services lost the override, never open default.
    static func matchesLaunch(_ args: [String]) -> Bool {
        guard args.first == "--managed-vm" else { return true }
        guard args.count == 2, let path = ProcessInfo.processInfo.environment["CLAUDE_CAGE_CONFIG"],
              path.hasPrefix("/"), let reply = try? run(["action": "open", "id": args[1]]) else { return false }
        return reply.config == path
    }
}

@MainActor
final class VMManager: ObservableObject {
    @Published private(set) var rows: [LocalVM] = []
    @Published private(set) var busy = Set<String>()
    @Published private(set) var refreshing = false
    @Published var message = ""
    private var refreshAgain = false
    private var window: NSWindow?
    private weak var workbench: NSWindow?
    private var showChooser: (() -> Void)?
    var visible: Bool { window?.isVisible == true }

    func show(from parent: NSWindow, showChooser: @escaping () -> Void) {
        workbench = parent
        self.showChooser = showChooser
        if window == nil {
            let panel = NSWindow(contentViewController: NSHostingController(rootView: VMList(manager: self)))
            panel.styleMask = [.titled, .closable, .resizable, .miniaturizable]
            panel.setContentSize(NSSize(width: 860, height: 510))
            panel.isReleasedWhenClosed = false
            panel.center()
            window = panel
        }
        window?.title = CageLanguage.text("虚拟机管理")
        window?.makeKeyAndOrderFront(nil)
        refresh()
    }

    func refresh() {
        if refreshing { refreshAgain = true; return }
        refreshing = true
        request(["action": "list"]) { reply in
            self.refreshing = false
            self.rows = reply?.rows ?? []
            if self.refreshAgain { self.refreshAgain = false; self.refresh() }
        }
    }

    static func issueText(_ issue: String) -> String {
        switch issue {
        case "name": return CageLanguage.text("名称限 1–32 个字符，名称和目录均不能重复。")
        case "profile": return CageLanguage.text("请检查配置目录、权限和路径长度。")
        case "busy": return CageLanguage.text("环境正在执行其他操作，请稍后重试")
        case "resources": return CageLanguage.text("请检查 CPU 和内存分配。")
        case "state": return CageLanguage.text("无法确认环境状态，请刷新或进入工作台检查。")
        default: return CageLanguage.text("操作失败，请在工作台查看详情。")
        }
    }

    private func request(_ values: [String: String], target: String = "", completion: @escaping (VMReply?) -> Void) {
        Task {
            let reply = try? await Task.detached(priority: .userInitiated) { try VMHelper.run(values) }.value
            if reply == nil || reply?.issue != nil {
                message = target + Self.issueText(reply?.issue ?? "state")
                completion(nil)
            } else {
                completion(reply)
            }
        }
    }

    func add(existing: Bool) {
        guard !busy.contains("add") else { return }
        var values = ["action": existing ? "add" : "create"]
        if existing {
            let picker = NSOpenPanel()
            picker.title = CageLanguage.text("添加已有环境")
            picker.message = CageLanguage.text("请选择个人目录下包含 config.json 的私有 Cage 文件夹。")
            picker.canChooseDirectories = true
            picker.canChooseFiles = false
            picker.allowsMultipleSelection = false
            picker.showsHiddenFiles = true
            picker.resolvesAliases = false
            guard picker.runModal() == .OK, let url = picker.url else { return }
            values["directory"] = url.path
        }
        let alert = NSAlert()
        alert.messageText = existing ? CageLanguage.text("添加已有环境") : CageLanguage.text("新建环境")
        alert.informativeText = values["directory"] ?? CageLanguage.text("新环境使用独立配置。创建后请进入工作台完成初始化。")
        let name = NSTextField(frame: NSRect(x: 0, y: 0, width: 300, height: 24))
        name.placeholderString = CageLanguage.text("名称")
        alert.accessoryView = name
        alert.window.initialFirstResponder = name
        alert.addButton(withTitle: CageLanguage.text("保存"))
        alert.addButton(withTitle: CageLanguage.text("取消"))
        guard alert.runModal() == .alertFirstButtonReturn else { return }
        values["name"] = name.stringValue
        busy.insert("add")
        message = ""
        request(values) { reply in
            self.busy.remove("add")
            if reply != nil { self.refresh() }
        }
    }

    func act(_ action: String, on vm: LocalVM) {
        guard !busy.contains(vm.id) else { return }
        if action == "stop" || action == "restart" {
            let alert = NSAlert()
            alert.alertStyle = .warning
            let title = action == "stop" ? CageLanguage.text("停止") : CageLanguage.text("重启")
            alert.messageText = "\(title) · \(vm.label)"
            alert.informativeText = CageLanguage.text("这会中断该虚拟机的终端和后台任务，请先保存工作。")
            alert.addButton(withTitle: CageLanguage.text("取消"))
            alert.addButton(withTitle: title).hasDestructiveAction = true
            guard alert.runModal() == .alertSecondButtonReturn else { return }
        }
        busy.insert(vm.id)
        message = ""
        request(["action": action, "id": vm.id, "revision": vm.revision], target: vm.label + "  ") { reply in
            if action == "open", let path = reply?.config, path.hasPrefix("/") {
                if vm.current {
                    self.workbench?.makeKeyAndOrderFront(nil)
                    self.showChooser?()
                } else {
                    var env = CageProfile.relaunchEnvironment()
                    env["CLAUDE_CAGE_CONFIG"] = path
                    env["CAGE_DESKTOP_WINDOW_ONLY"] = "0"
                    let configuration = NSWorkspace.OpenConfiguration()
                    configuration.activates = true
                    configuration.createsNewApplicationInstance = true
                    configuration.arguments = ["--managed-vm", vm.id]
                    configuration.environment = env
                    NSWorkspace.shared.openApplication(at: Bundle.main.bundleURL, configuration: configuration) { app, error in
                        DispatchQueue.main.async {
                            if error != nil || app == nil { self.message = vm.label + "  " + Self.issueText("job") }
                            self.busy.remove(vm.id)
                        }
                    }
                    return
                }
            }
            self.busy.remove(vm.id)
            self.refresh()
        }
    }
}

struct VMList: View {
    @ObservedObject var manager: VMManager

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 12) {
                Image(systemName: "desktopcomputer").font(.title).foregroundStyle(.tint)
                VStack(alignment: .leading, spacing: 3) {
                    Text(CageLanguage.text("本机环境")).font(.title2.bold())
                    Text("\(manager.rows.filter(\.running).count) / \(manager.rows.count)  " + CageLanguage.text("运行中"))
                        .font(.callout).foregroundStyle(.secondary)
                }
                Spacer()
                Button { manager.refresh() } label: {
                    Image(systemName: "arrow.clockwise")
                }.help(CageLanguage.text("刷新")).disabled(manager.refreshing)
                Button(CageLanguage.text("添加已有环境")) { manager.add(existing: true) }
                    .disabled(manager.busy.contains("add"))
                Button { manager.add(existing: false) } label: {
                    Label(CageLanguage.text("新建环境"), systemImage: "plus")
                }.buttonStyle(.borderedProminent).disabled(manager.busy.contains("add"))
            }.controlSize(.large).padding(20)
            Divider()
            if !manager.message.isEmpty {
                HStack {
                    Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                    Text(manager.message).fixedSize(horizontal: false, vertical: true)
                    Spacer()
                    Button { manager.message = "" } label: { Image(systemName: "xmark") }.buttonStyle(.plain)
                }.padding(.horizontal, 20).padding(.vertical, 10).background(.orange.opacity(0.10))
            }
            ScrollView {
                LazyVStack(spacing: 10) {
                    if manager.rows.isEmpty && manager.refreshing { ProgressView().padding() }
                    ForEach(manager.rows) { vm in
                        VMLine(vm: vm, busy: manager.busy.contains(vm.id)) { manager.act($0, on: vm) }
                    }
                }.padding(18)
            }
            Divider()
            HStack {
                Image(systemName: "slider.horizontal.3")
                Text(CageLanguage.text("CPU 和内存为配置值，可在对应工作台调整。"))
                Spacer()
                if manager.refreshing { ProgressView().controlSize(.small) }
            }.font(.callout).foregroundStyle(.secondary).padding(.horizontal, 20).padding(.vertical, 12)
        }
        .frame(minWidth: 780, minHeight: 360)
        .background(Color(nsColor: .windowBackgroundColor))
        .onReceive(Timer.publish(every: 10, on: .main, in: .common).autoconnect()) { _ in
            if manager.visible && !manager.refreshing { manager.refresh() }
        }
    }
}

private struct VMLine: View {
    let vm: LocalVM
    let busy: Bool
    let perform: (String) -> Void

    var status: (String, Color) {
        switch busy ? "busy" : vm.state {
        case "running": return (CageLanguage.text("运行中"), .green)
        case "stopped": return (CageLanguage.text("已停止"), .secondary)
        case "setup": return (CageLanguage.text("未初始化"), .orange)
        case "busy": return (CageLanguage.text("操作中"), .blue)
        case "locked": return (CageLanguage.text("已锁定"), .orange)
        default: return (CageLanguage.text("异常"), .red)
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 16) {
                Image(systemName: vm.isDefault ? "desktopcomputer" : "square.stack.3d.up")
                    .font(.system(size: 19, weight: .medium)).foregroundStyle(.tint)
                    .frame(width: 40, height: 40).background(Color.accentColor.opacity(0.09), in: RoundedRectangle(cornerRadius: 10))
                VStack(alignment: .leading, spacing: 5) {
                    HStack(spacing: 6) {
                        Text(vm.title).font(.headline).lineLimit(1).help(vm.label)
                        if vm.current { Text(CageLanguage.text("当前")).font(.caption).foregroundStyle(.tint).fixedSize() }
                    }
                    Text(String(vm.id.prefix(8))).font(.system(.callout, design: .monospaced)).foregroundStyle(.secondary)
                }.frame(minWidth: 100, maxWidth: .infinity, alignment: .leading)
                VStack(alignment: .leading, spacing: 5) {
                    HStack(spacing: 6) {
                        Circle().fill(status.1).frame(width: 8, height: 8)
                        Text(status.0).fontWeight(.medium)
                        if vm.state == "locked" { Text(vm.running ? CageLanguage.text("运行中") : CageLanguage.text("已停止")).foregroundStyle(.secondary) }
                    }
                    HStack(spacing: 5) {
                        if vm.cpus > 0 {
                            Text("\(vm.cpus) CPU  ·  \(vm.memory) GiB")
                            if vm.automatic { Text(CageLanguage.text("· 自动")) }
                        } else { Text("—") }
                    }.font(.callout).foregroundStyle(.secondary)
                }.frame(minWidth: 166, alignment: .leading)
                HStack(spacing: 8) {
                    if vm.state == "running" {
                        Button(CageLanguage.text("重启")) { perform("restart") }
                        Button(CageLanguage.text("停止")) { perform("stop") }
                    } else if vm.state == "stopped" {
                        Button(CageLanguage.text("启动")) { perform("start") }
                    }
                    Button(vm.state == "setup" ? CageLanguage.text("初始化") : vm.state == "locked" ? CageLanguage.text("解锁") : CageLanguage.text("进入工作台")) { perform("open") }
                        .disabled(vm.issue == "profile")
                }
                .frame(minWidth: 214, alignment: .trailing)
                .disabled(busy)
            }
            if !vm.issue.isEmpty {
                Text(VMManager.issueText(vm.issue)).font(.callout).foregroundStyle(.orange)
            }
        }.padding(16)
        .background(Color(nsColor: .controlBackgroundColor), in: RoundedRectangle(cornerRadius: 12))
        .overlay(RoundedRectangle(cornerRadius: 12).stroke(.quaternary))
    }
}
