#if canImport(UIKit)
import SwiftUI
import UIKit
import Wire

/// Which row stands first on the screen, and what is unfolded. A screen that
/// gives the same one to its next view has the list come back as it was.
@MainActor
public final class TranscriptPlace {
    /// The first row and how far it is scrolled off; nil at the end.
    var row: (id: String, off: CGFloat)?
    var toggled: Set<String> = []
    public init() {}
}

/// The transcript of a conversation: a UIKit list, made for long ones and for
/// text that grows. Rows are laid out away from the main thread and only
/// drawn on it. It stays at the end while it is at the end, and keeps its
/// place otherwise, whatever comes above or below.
///
/// `footer` follows the last row and scrolls with it: the open question, what
/// waits to be sent. It gets no environment but what is given to it here.
///
/// It fills the screen below the bars and keeps its ends clear of them, of
/// the keyboard and of whatever a `safeAreaBar` around it adds.
public struct TranscriptView<Footer: View>: View {
    let content: TranscriptContent
    let actions: TranscriptActions
    let footer: Footer
    let place: TranscriptPlace?

    public init(content: TranscriptContent, actions: TranscriptActions, place: TranscriptPlace? = nil, @ViewBuilder footer: () -> Footer) {
        self.content = content
        self.actions = actions
        self.place = place
        self.footer = footer()
    }

    public var body: some View {
        GeometryReader { g in
            // UIKit is not told of insets that SwiftUI made.
            TranscriptHost(content: content, actions: actions, footer: footer, insets: g.safeAreaInsets, place: place).ignoresSafeArea(edges: .vertical)
        }
    }
}

private struct TranscriptHost<Footer: View>: UIViewRepresentable {
    let content: TranscriptContent
    let actions: TranscriptActions
    let footer: Footer
    let insets: EdgeInsets
    let place: TranscriptPlace?

    func makeUIView(context: Context) -> TranscriptList {
        let l = TranscriptList()
        if let place { l.comeBack(to: place) }
        return l
    }

    func updateUIView(_ view: TranscriptList, context: Context) {
        view.actions = actions
        view.inset(top: insets.top, bottom: insets.bottom)
        view.setFooter(Footer.self == EmptyView.self ? nil : UIHostingConfiguration {
            footer.fixedSize(horizontal: false, vertical: true)
                .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { [weak view] in view?.footer(height: $0) }
                .frame(maxHeight: .infinity, alignment: .top)
        }.margins(.all, 0))
        view.set(content)
    }
}

extension TranscriptView where Footer == EmptyView {
    public init(content: TranscriptContent, actions: TranscriptActions) {
        self.init(content: content, actions: actions) { EmptyView() }
    }
}

/// The list behind `TranscriptView`.
public final class TranscriptList: UIView, UICollectionViewDataSource, UICollectionViewDelegate {
    var actions: TranscriptActions?

    private let flow = ListLayout()
    private let list: UICollectionView
    private let engine = TranscriptEngine()
    private var content = TranscriptContent(items: [])
    private var toggled: Set<String> = []
    private var footer: (any UIContentConfiguration)?
    /// A layout is being made; `stale` asks for another one after it.
    private var busy = false
    private var stale = false
    private var generation = 0
    private var style: Style?
    /// The list follows its end.
    fileprivate var pinned = true { didSet { if pinned { place?.row = nil } } }
    private var place: TranscriptPlace?
    /// The row to come back to, until it is there.
    private var wanted: (id: String, off: CGFloat)?
    /// The first item that something older was asked for, and how often that
    /// failed since it last did not.
    private var asked: String?
    private var failures = 0
    private let down = UIButton(configuration: .glass())
    private static let photos = NSCache<NSString, NSData>()

    /// Called after each new layout, for the measurements.
    var laidOut: ((Laid) -> Void)?
    var laid: Laid { flow.laid }
    var scroll: UIScrollView { list }

    init() {
        list = UICollectionView(frame: .zero, collectionViewLayout: flow)
        super.init(frame: .zero)
        backgroundColor = Palette.ground
        list.backgroundColor = Palette.ground
        list.dataSource = self
        list.delegate = self
        list.alwaysBounceVertical = true
        list.keyboardDismissMode = .interactive
        list.contentInsetAdjustmentBehavior = .never
        list.register(RowCell.self, forCellWithReuseIdentifier: RowCell.name)
        list.register(UICollectionViewCell.self, forCellWithReuseIdentifier: "footer")
        list.accessibilityLabel = "Transcript"
        addSubview(list)
        down.configuration?.image = UIImage(systemName: "arrow.down", withConfiguration: UIImage.SymbolConfiguration(weight: .semibold))
        down.configuration?.cornerStyle = .capsule
        down.configuration?.baseForegroundColor = Palette.ink
        down.accessibilityLabel = "Go to the end"
        down.addAction(UIAction { [weak self] _ in self?.toEnd(animated: !UIAccessibility.isReduceMotionEnabled) }, for: .primaryActionTriggered)
        down.alpha = 0
        addSubview(down)
        registerForTraitChanges([UITraitPreferredContentSizeCategory.self, UITraitLegibilityWeight.self]) { (v: TranscriptList, _) in v.restyle() }
    }

    required init?(coder: NSCoder) { fatalError("not in a storyboard") }

    func comeBack(to p: TranscriptPlace) {
        (place, wanted, toggled) = (p, p.row, p.toggled)
        if wanted != nil { pinned = false; p.row = wanted }
    }

    func set(_ new: TranscriptContent) {
        content = new
        lay()
    }

    func setFooter(_ new: (any UIContentConfiguration)?) {
        let had = footer != nil
        footer = new
        if had != (new != nil) {
            flow.hasFooter = new != nil
            list.reloadData()
        } else if let new, let cell = list.cellForItem(at: IndexPath(item: 0, section: 1)) {
            cell.contentConfiguration = new
        }
    }

    fileprivate func footer(height: CGFloat) {
        guard abs(flow.footer - height) > 0.5 else { return }
        flow.footer = height
        flow.invalidateLayout()
        list.layoutIfNeeded()
        if pinned { toEnd(animated: false) }
    }

    // Laying out.

    public override func layoutSubviews() {
        super.layoutSubviews()
        let turned = list.bounds.width != bounds.width
        list.frame = bounds
        let inset = list.contentInset.bottom
        down.frame = CGRect(x: bounds.width - 60, y: bounds.height - inset - 56, width: 44, height: 44)
        if style == nil { style = Style(traitCollection) }
        if turned { restyle() }
    }

    /// What bars, the keyboard and the composer cover.
    func inset(top: CGFloat, bottom: CGFloat) {
        let new = UIEdgeInsets(top: top, left: 0, bottom: bottom, right: 0)
        guard list.contentInset != new else { return }
        list.contentInset = new
        list.verticalScrollIndicatorInsets = new
        setNeedsLayout()
        if pinned { toEnd(animated: false) }
    }

    private func restyle() {
        style = Style(traitCollection)
        generation += 1
        lay()
    }

    private func lay() {
        guard bounds.width > 0, let style else { return }
        if busy {
            stale = true
            return
        }
        busy = true
        let width = bounds.width, generation = generation, content = content, toggled = toggled
        Task {
            // The end of a long conversation first: it is what is looked at.
            if flow.laid.rows.isEmpty, wanted == nil, content.items.count > 200 {
                var end = content
                end.items = Array(content.items.suffix(60))
                end.omitted = content.omitted + content.items.count - end.items.count
                end.hasOlder = true
                let first = await engine.lay(end, toggled: toggled, style: style, width: width)
                apply(first, generation)
            }
            let laid = await engine.lay(content, toggled: toggled, style: style, width: width)
            if width == bounds.width { apply(laid, generation) }
            busy = false
            if stale {
                stale = false
                lay()
            }
        }
    }

    private var shown = -1

    private func apply(_ new: Laid, _ generation: Int) {
        let old = flow.laid
        let inset = list.adjustedContentInset
        // What stands first on the screen stays where it is.
        let top = list.contentOffset.y + inset.top
        let at = min(old.row(at: max(top, 0)), max(old.rows.count - 1, 0))
        var anchor = old.rows.isEmpty ? nil : (old.rows[at].id, top - old.tops[at])
        if let w = wanted, !new.rows.isEmpty {
            wanted = nil
            if new.rows.contains(where: { $0.id == w.id }) { anchor = (w.id, w.off) } else { pinned = true }
        }

        var head = 0
        let least = min(old.rows.count, new.rows.count)
        while head < least, old.rows[head].id == new.rows[head].id { head += 1 }
        var tail = 0
        while tail < least - head, old.rows[old.rows.count - 1 - tail].id == new.rows[new.rows.count - 1 - tail].id { tail += 1 }
        let gone = old.rows.count - head - tail, came = new.rows.count - head - tail

        shown = generation
        UIView.performWithoutAnimation {
            if gone == 0, came == 0 {
                flow.laid = new
                flow.invalidateLayout()
            } else if old.rows.isEmpty || gone + came > 400 {
                flow.laid = new
                list.reloadData()
            } else {
                list.performBatchUpdates {
                    flow.laid = new
                    list.deleteItems(at: (head..<(head + gone)).map { IndexPath(item: $0, section: 0) })
                    list.insertItems(at: (head..<(head + came)).map { IndexPath(item: $0, section: 0) })
                }
            }
            for ip in list.indexPathsForVisibleItems where ip.section == 0 && ip.item < new.rows.count {
                if let cell = list.cellForItem(at: ip) as? RowCell { fill(cell, ip.item) }
            }
            list.layoutIfNeeded()
            if pinned {
                toEnd(animated: false)
            } else if let (id, delta) = anchor, let i = new.rows.firstIndex(where: { $0.id == id }) {
                let y = new.tops[i] + delta - inset.top
                if abs(y - list.contentOffset.y) > 0.5 { list.contentOffset.y = max(y, -inset.top) }
            }
        }
        laidOut?(new)
        // A short one is at its start without having been scrolled.
        reachUp()
    }

    /// Where the end is in sight. Of a footer that is higher than the screen,
    /// such as a long question, it is the start.
    private var bottom: CGFloat {
        let inset = list.adjustedContentInset
        if flow.hasFooter, flow.footer > list.bounds.height - inset.top - inset.bottom { return flow.laid.height - inset.top }
        return max(flow.collectionViewContentSize.height + list.adjustedContentInset.bottom - list.bounds.height, -list.adjustedContentInset.top)
    }

    func toEnd(animated: Bool) {
        pinned = true
        list.setContentOffset(CGPoint(x: 0, y: bottom), animated: animated)
    }

    // The list.

    public func numberOfSections(in _: UICollectionView) -> Int { footer == nil ? 1 : 2 }

    public func collectionView(_: UICollectionView, numberOfItemsInSection section: Int) -> Int { section == 0 ? flow.laid.rows.count : 1 }

    public func collectionView(_ list: UICollectionView, cellForItemAt ip: IndexPath) -> UICollectionViewCell {
        if ip.section == 1 {
            let cell = list.dequeueReusableCell(withReuseIdentifier: "footer", for: ip)
            cell.contentConfiguration = footer
            return cell
        }
        let cell = list.dequeueReusableCell(withReuseIdentifier: RowCell.name, for: ip) as! RowCell
        fill(cell, ip.item)
        return cell
    }

    private func fill(_ cell: RowCell, _ i: Int) {
        let row = flow.laid.rows[i], layout = flow.laid.layouts[i]
        let read = actions?.image
        cell.show(row, layout, generation: shown) { n in
            let key = "\(row.item)/\(n)" as NSString
            if let d = Self.photos.object(forKey: key) { return d as Data }
            guard let read else { throw CancellationError() }
            let d = try await read(row.item, n)
            Self.photos.setObject(d as NSData, forKey: key, cost: d.count)
            return d
        }
        cell.openLink = { [weak self] in self?.actions?.openLink($0) }
        speak(cell, row, layout)
    }

    private func speak(_ cell: RowCell, _ row: Row, _ layout: RowLayout) {
        cell.accessibilityLabel = [row.mark?.word ?? "", layout.spoken].filter { !$0.isEmpty }.joined(separator: ". ")
        var traits: UIAccessibilityTraits = []
        if row.tap != nil { traits.insert(.button) } else { traits.insert(.staticText) }
        if row.mark == .you { traits.insert(.header) }
        if case .text(.heading) = row.part { traits.insert(.header) }
        if row.mark == .working { traits.insert(.updatesFrequently) }
        cell.accessibilityTraits = traits
        cell.accessibilityHint = switch row.tap {
        case .fold(let id)?: toggled.contains(id) ? "Closes it" : "Shows all of it"
        case .agent?: "Opens its transcript"
        default: nil
        }
        cell.accessibilityCustomActions = layout.links.map { l in
            UIAccessibilityCustomAction(name: "Open the link to \(l.url.host() ?? l.url.absoluteString)") { [weak self] _ in
                self?.actions?.openLink(l.url)
                return true
            }
        }
    }

    public func collectionView(_: UICollectionView, shouldHighlightItemAt ip: IndexPath) -> Bool {
        guard ip.section == 0 else { return false }
        if case .images = flow.laid.rows[ip.item].part { return true }
        return flow.laid.rows[ip.item].tap != nil
    }

    public func collectionView(_ list: UICollectionView, didSelectItemAt ip: IndexPath) {
        list.deselectItem(at: ip, animated: false)
        guard ip.section == 0 else { return }
        let row = flow.laid.rows[ip.item]
        switch row.tap {
        case .fold(let id)?:
            // What opens stays where it was tapped.
            pinned = false
            if toggled.remove(id) == nil { toggled.insert(id) }
            place?.toggled = toggled
            lay()
        case .whole?: actions?.showWhole(row.item)
        case .agent?: actions?.openAgent(row.item)
        case nil:
            guard case .images = row.part, let cell = list.cellForItem(at: ip) as? RowCell, let open = actions?.openImage else { return }
            let n = cell.photo(at: list.panGestureRecognizer.location(in: cell)) ?? 0
            if let d = Self.photos.object(forKey: "\(row.item)/\(n)" as NSString) { open(d as Data) }
        }
    }

    public func collectionView(_: UICollectionView, contextMenuConfigurationForItemsAt ips: [IndexPath], point: CGPoint) -> UIContextMenuConfiguration? {
        guard let ip = ips.first, ip.section == 0, ip.item < flow.laid.rows.count else { return nil }
        let row = flow.laid.rows[ip.item]
        guard let item = content.items.first(where: { $0.id == row.item }) else { return nil }
        let menu = menu(row, flow.laid.layouts[ip.item], item)
        return menu.isEmpty ? nil : UIContextMenuConfiguration(actionProvider: { _ in UIMenu(children: menu) })
    }

    private func menu(_ row: Row, _ layout: RowLayout, _ item: Item) -> [UIMenuElement] {
        func copy(_ title: String, _ text: String) -> UIAction {
            UIAction(title: title, image: UIImage(systemName: "doc.on.doc")) { _ in UIPasteboard.general.string = text }
        }
        var out: [UIMenuElement] = []
        switch item.type {
        case .command:
            out.append(copy("Copy Command", item.command))
            if !item.output.isEmpty { out.append(copy("Copy Output", item.output.plain())) }
        case .fileChange:
            for f in item.files.prefix(8) {
                out.append(UIAction(title: item.files.count == 1 ? "Show in Changes" : Words.path(f.path, item.cwd), image: UIImage(systemName: "plus.forwardslash.minus")) { [weak self] _ in self?.actions?.openFile(item.id, f.path) })
            }
            out.append(copy("Copy Path", item.files.map(\.path).joined(separator: "\n")))
        default:
            if !item.text.isEmpty { out.append(copy("Copy Message", item.text)) }
            if case .code(let t, _, _) = row.part { out.insert(copy("Copy Code", t), at: 0) } else if row.id != item.id, !layout.spoken.isEmpty { out.append(copy("Copy This Paragraph", layout.spoken)) }
        }
        if item.type == .user {
            if let rewind = actions?.rewind {
                out.append(UIAction(title: "Go Back to Before This…", image: UIImage(systemName: "arrow.counterclockwise")) { _ in rewind(item.id) })
            }
            if let fork = actions?.fork {
                out.append(UIAction(title: "Fork Before This", image: UIImage(systemName: "arrow.triangle.branch")) { _ in fork(item.id) })
            }
        }
        return out
    }

    public func scrollViewDidScroll(_ s: UIScrollView) {
        let away = bottom - s.contentOffset.y
        if s.isTracking || s.isDecelerating { pinned = abs(away) < 40 }
        if !pinned, wanted == nil, !flow.laid.rows.isEmpty {
            let top = s.contentOffset.y + list.adjustedContentInset.top, i = min(flow.laid.row(at: max(top, 0)), flow.laid.rows.count - 1)
            place?.row = (flow.laid.rows[i].id, top - flow.laid.tops[i])
        }
        let show: CGFloat = away > max(s.bounds.height * 0.6, 200) ? 1 : 0
        if down.alpha != show { UIView.animate(withDuration: 0.2) { self.down.alpha = show } }
        reachUp()
    }

    /// Asks for what came before once its place is near. Without an answer,
    /// as while the machine is out of reach, it is asked again while the user
    /// stays there: nothing else would.
    private func reachUp() {
        guard content.hasOlder, list.contentOffset.y < list.bounds.height * 1.5, let first = content.items.first?.id, asked != first, let load = actions?.loadOlder else { return }
        asked = first
        Task { [weak self] in
            do {
                try await load()
                self?.failures = 0
            } catch {
                guard let n = self?.failures else { return }
                self?.failures = n + 1
                try? await Task.sleep(for: .seconds(2 << min(n, 2)))
                guard let self, asked == first else { return }
                asked = nil
                reachUp()
            }
        }
    }
}

/// Rows below each other at the heights the engine gave them, and the footer,
/// whose height SwiftUI tells.
private final class ListLayout: UICollectionViewLayout {
    var laid = Laid()
    var hasFooter = false
    var footer: CGFloat = 60

    override var collectionViewContentSize: CGSize {
        CGSize(width: collectionView?.bounds.width ?? 0, height: laid.height + (hasFooter ? footer : 0))
    }

    override func layoutAttributesForElements(in rect: CGRect) -> [UICollectionViewLayoutAttributes]? {
        var out: [UICollectionViewLayoutAttributes] = []
        var i = laid.row(at: rect.minY)
        while i < laid.rows.count, laid.tops[i] < rect.maxY {
            out.append(attributes(i))
            i += 1
        }
        if hasFooter, rect.maxY >= laid.height { out.append(footerAttributes()) }
        return out
    }

    override func layoutAttributesForItem(at ip: IndexPath) -> UICollectionViewLayoutAttributes? {
        if ip.section == 1 { return hasFooter ? footerAttributes() : nil }
        return ip.item < laid.rows.count ? attributes(ip.item) : nil
    }

    private func attributes(_ i: Int) -> UICollectionViewLayoutAttributes {
        let a = UICollectionViewLayoutAttributes(forCellWith: IndexPath(item: i, section: 0))
        a.frame = CGRect(x: 0, y: laid.tops[i], width: collectionView?.bounds.width ?? laid.width, height: laid.layouts[i].height)
        return a
    }

    private func footerAttributes() -> UICollectionViewLayoutAttributes {
        let a = UICollectionViewLayoutAttributes(forCellWith: IndexPath(item: 0, section: 1))
        a.frame = CGRect(x: 0, y: laid.height, width: collectionView?.bounds.width ?? laid.width, height: footer)
        return a
    }
}
#endif
