const server = "http://127.0.0.1:49731";
const extension = globalThis.browser ?? globalThis.chrome;

async function startDownload(url) {
    try {
        const target = new URL(url);
        if (target.protocol !== "https:" || target.username || target.password || target.hash) {
            return false;
        }
        const options = { credentials: "omit", redirect: "error", cache: "no-store" };
        const session = await fetch(server + "/api/session", {
            ...options,
            signal: AbortSignal.timeout(2000)
        });
        if (!session.ok) {
            return false;
        }
        const { token } = await session.json();
        if (typeof token !== "string" || !token) {
            return false;
        }
        const response = await fetch(server + "/api/prepare", {
            ...options,
            method: "POST",
            headers: { "Content-Type": "application/json", "X-Linkbond-Token": token },
            body: JSON.stringify({ url }),
            signal: AbortSignal.timeout(15000)
        });
        if (!response.ok) {
            return false;
        }
        const { path } = await response.json();
        if (typeof path !== "string" || !/^\/file\/[0-9a-f]{32}$/.test(path)) {
            return false;
        }
        // Keep the one-use ticket in the extension. The browser handles the
        // Content-Disposition attachment as an ordinary browser download.
        await extension.tabs.create({ url: server + path, active: false });
        return true;
    } catch {
        return false;
    }
}

extension.runtime.onMessage.addListener((message, sender, sendResponse) => {
    if (message?.action === "download" && sender.tab && sender.url?.startsWith("https://")) {
        startDownload(message.url).then(sendResponse);
        return true;
    }
});

async function registerMenu() {
    await extension.contextMenus.removeAll();
    extension.contextMenus.create({
        id: "download",
        title: "Download with LinkBond",
        contexts: ["link"],
        documentUrlPatterns: ["https://*/*"],
        targetUrlPatterns: ["https://*/*"]
    });
}
extension.runtime.onInstalled.addListener(registerMenu);
extension.runtime.onStartup.addListener(registerMenu);

extension.contextMenus.onClicked.addListener(async (info) => {
    if (info.menuItemId !== "download" || !info.linkUrl?.startsWith("https://")) {
        return;
    }
    if (!await startDownload(info.linkUrl)) {
        await extension.tabs.create({ url: info.linkUrl });
    }
});
