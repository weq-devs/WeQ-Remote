(function (report) {
    if (window.__weqMenuObserved) return;
    window.__weqMenuObserved = true;
    var frame = 0;
    var active = null;
    var ready = false;
    var selector = 'button.weq-remote-shell-menu';
    var observer = new MutationObserver(schedule);
    var attrObserver = new MutationObserver(schedule);
    var attrTarget = null;
    function publish(value) {
        if (value === ready) return;
        ready = value;
        report(value);
    }
    function clearAttrObserver() {
        attrObserver.disconnect();
        attrTarget = null;
    }
    function watchAttributes(button) {
        if (attrTarget === button) return;
        attrObserver.disconnect();
        attrTarget = button;
        for (var node = button; node; node = node.parentElement) {
            attrObserver.observe(node, {
                attributes: true,
                attributeFilter: ['class', 'style', 'disabled', 'hidden', 'inert', 'aria-hidden', 'data-weq-layout'],
            });
        }
    }
    function watchUntilReady() {
        clearAttrObserver();
        observer.observe(document.documentElement, { subtree: true, childList: true });
        window.addEventListener('resize', schedule);
        window.addEventListener('load', schedule);
    }
    function follow(button) {
        active = button;
        clearAttrObserver();
        observer.disconnect();
        window.removeEventListener('resize', schedule);
        window.removeEventListener('load', schedule);
        // 接手后只跟踪入口退出 DOM，不响应聊天列表更新或详情页临时隐藏顶栏。
        for (var parent = button.parentElement; parent; parent = parent.parentElement)
            observer.observe(parent, {childList: true});
    }
    function isVisible(button) {
        if (typeof button.checkVisibility === 'function') {
            return button.checkVisibility({ checkOpacity: true, checkVisibilityCSS: true });
        }
        var style = getComputedStyle(button);
        return style.display !== 'none' && style.visibility !== 'hidden' && style.opacity !== '0';
    }
    function check() {
        frame = 0;
        var buttons = document.querySelectorAll(selector);
        if (!buttons.length) clearAttrObserver();
        for (var button of buttons) {
            if (typeof window.weqRemoteShell?.openMenu !== 'function') break;
            if (button.disabled || button.closest('[inert], [aria-hidden="true"]')) {
                watchAttributes(button);
                continue;
            }
            if (!isVisible(button)) {
                watchAttributes(button);
                continue;
            }
            var rect = button.getBoundingClientRect();
            if (rect.width < 1 || rect.height < 1) {
                watchAttributes(button);
                continue;
            }
            follow(button);
            publish(true);
            return;
        }
        if (ready && buttons.length) { follow(buttons[0]); return; }
        if (active) {
            active = null;
            observer.disconnect();
            watchUntilReady();
        }
        publish(false);
    }
    function schedule() {
        if (!active?.isConnected && !frame) frame = requestAnimationFrame(check);
    }
    watchUntilReady();
    schedule();
})
