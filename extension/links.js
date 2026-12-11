const extension = globalThis.browser ?? globalThis.chrome;

// Observe ordinary navigation after the site's click handlers have run.
window.addEventListener("click", async (event) => {
    if (!event.isTrusted || event.defaultPrevented || !event.cancelable ||
        event.button !== 0 || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) {
        return;
    }
    const link = event.composedPath().find(node => node instanceof HTMLAnchorElement);
    if (!link || link.protocol !== "https:" || link.username || link.password || link.hash ||
        link.hasAttribute("onclick") || link.isContentEditable) {
        return;
    }
    const target = link.target || document.querySelector("base[target]")?.target;
    if (target && target.toLowerCase() !== "_self") {
        return;
    }
    const archive = /\.(zip|dmg|iso|pkg|7z|rar|tar|gz|tgz|bz2|tbz2|xz|txz|zst)$/i;
    if (!link.hasAttribute("download") && !archive.test(link.pathname)) {
        return;
    }

    // Preserve the clicked destination even if the site changes its DOM during
    // the probe. A detached anchor avoids firing the site's handlers twice.
    const fallback = document.createElement("a");
    fallback.href = link.href;
    fallback.target = "_self";
    fallback.rel = link.rel;
    fallback.referrerPolicy = link.referrerPolicy;
    if (link.hasAttribute("download")) {
        fallback.download = link.download;
    }
    event.preventDefault();
    try {
        const accepted = await extension.runtime.sendMessage({ action: "download", url: fallback.href });
        if (accepted === true) {
            return;
        }
    } catch {
        // The extension may have been disabled or its worker may have stopped.
    }
    fallback.click();
});
