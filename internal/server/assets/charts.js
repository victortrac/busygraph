/*!
 * BusyGraph Charts - Zero-dependency Canvas 2D chart renderer.
 * Supports line, vertical bar, and horizontal bar charts with HiDPI scaling,
 * ResizeObserver responsiveness, shared timeScale domain/tick alignment,
 * synchronized cross-chart hover, unit-aware ticks/tooltips, and keyboard inspection.
 */
(function (root) {
    'use strict';

    const DEFAULT_FONT_FAMILY = '"Avenir Next", "IBM Plex Sans", "Adwaita Sans", "Segoe UI Variable", "SF Pro Text", "Segoe UI", "DejaVu Sans", "Noto Sans Symbols 2", sans-serif';

    function clamp(val, min, max) {
        return Math.max(min, Math.min(max, val));
    }

    function formatNumber(val) {
        if (!Number.isFinite(val)) return '0';
        if (Math.abs(val - Math.round(val)) < 1e-6) {
            return Math.round(val).toLocaleString();
        }
        if (Math.abs(val) >= 10) {
            return val.toFixed(1);
        }
        return parseFloat(val.toFixed(2)).toString();
    }

    function formatLocalDayKeyFromUnix(unixSeconds) {
        if (!Number.isFinite(unixSeconds)) return '';
        const d = new Date(unixSeconds * 1000);
        return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
    }

    function computeNiceScale(values, targetTicks) {
        const count = Math.max(3, targetTicks || 5);
        let rawMax = 0;
        let allIntegers = true;

        for (let i = 0; i < values.length; i++) {
            const v = Number(values[i]) || 0;
            if (v > rawMax) rawMax = v;
            if (Math.abs(v - Math.round(v)) > 1e-6) {
                allIntegers = false;
            }
        }

        if (rawMax <= 0) {
            return { min: 0, max: 5, step: 1, ticks: [0, 1, 2, 3, 4, 5] };
        }

        if (allIntegers && rawMax <= 5) {
            const top = Math.max(1, Math.ceil(rawMax));
            const ticks = [];
            for (let t = 0; t <= top; t++) ticks.push(t);
            return { min: 0, max: top, step: 1, ticks: ticks };
        }

        const roughStep = rawMax / (count - 1);
        const mag = Math.pow(10, Math.floor(Math.log10(roughStep)));
        const residual = roughStep / mag;

        let mult;
        if (residual <= 1) {
            mult = 1;
        } else if (residual <= 2) {
            mult = 2;
        } else if (residual <= 2.5 && (!allIntegers || mag >= 10)) {
            mult = 2.5;
        } else if (residual <= 5) {
            mult = 5;
        } else {
            mult = 10;
        }

        const step = mult * mag;
        const niceMax = Math.max(step, Math.ceil(rawMax / step) * step);
        const ticks = [];
        const stepsCount = Math.round(niceMax / step);
        for (let i = 0; i <= stepsCount; i++) {
            const tickVal = Number((i * step).toPrecision(12));
            ticks.push(tickVal);
        }

        return { min: 0, max: niceMax, step: step, ticks: ticks };
    }

    function drawRoundedRect(ctx, x, y, w, h, rTL, rTR, rBR, rBL) {
        if (w <= 0 || h <= 0) return;
        const maxR = Math.min(w / 2, h / 2);
        const tl = clamp(rTL || 0, 0, maxR);
        const tr = clamp(rTR || 0, 0, maxR);
        const br = clamp(rBR || 0, 0, maxR);
        const bl = clamp(rBL || 0, 0, maxR);

        ctx.beginPath();
        ctx.moveTo(x + tl, y);
        ctx.lineTo(x + w - tr, y);
        if (tr > 0) ctx.quadraticCurveTo(x + w, y, x + w, y + tr);
        ctx.lineTo(x + w, y + h - br);
        if (br > 0) ctx.quadraticCurveTo(x + w, y + h, x + w - br, y + h);
        ctx.lineTo(x + bl, y + h);
        if (bl > 0) ctx.quadraticCurveTo(x, y + h, x, y + h - bl);
        ctx.lineTo(x, y + tl);
        if (tl > 0) ctx.quadraticCurveTo(x, y, x + tl, y);
        ctx.closePath();
    }

    // Monotone cubic Hermite interpolation (Fritsch-Carlson) so smooth lines
    // never overshoot peaks or dip below zero on flat runs.
    function traceMonotonePath(ctx, points, tension) {
        const n = points.length;
        if (n === 0) return;
        ctx.moveTo(points[0].x, points[0].y);
        if (n === 1) return;

        if (!tension || tension <= 0 || n === 2) {
            for (let i = 1; i < n; i++) {
                ctx.lineTo(points[i].x, points[i].y);
            }
            return;
        }

        const dx = new Array(n - 1);
        const dy = new Array(n - 1);
        const slopes = new Array(n - 1);

        for (let i = 0; i < n - 1; i++) {
            dx[i] = points[i + 1].x - points[i].x;
            dy[i] = points[i + 1].y - points[i].y;
            slopes[i] = dx[i] > 0 ? dy[i] / dx[i] : 0;
        }

        const tangents = new Array(n);
        tangents[0] = slopes[0];
        tangents[n - 1] = slopes[n - 2];

        for (let i = 1; i < n - 1; i++) {
            if (slopes[i - 1] * slopes[i] <= 0) {
                tangents[i] = 0;
            } else {
                tangents[i] = (slopes[i - 1] + slopes[i]) * 0.5;
            }
        }

        for (let i = 0; i < n - 1; i++) {
            if (slopes[i] === 0) {
                tangents[i] = 0;
                tangents[i + 1] = 0;
            } else {
                const alpha = tangents[i] / slopes[i];
                const beta = tangents[i + 1] / slopes[i];
                const hypot = Math.hypot(alpha, beta);
                if (hypot > 3) {
                    const tau = 3 / hypot;
                    tangents[i] = tau * alpha * slopes[i];
                    tangents[i + 1] = tau * beta * slopes[i];
                }
            }
        }

        const smoothScale = clamp(tension * 3, 0, 1);
        for (let i = 0; i < n - 1; i++) {
            const p0 = points[i];
            const p1 = points[i + 1];
            const segDx = dx[i] / 3;
            const m0 = tangents[i] * smoothScale;
            const m1 = tangents[i + 1] * smoothScale;
            ctx.bezierCurveTo(
                p0.x + segDx,
                p0.y + m0 * segDx,
                p1.x - segDx,
                p1.y - m1 * segDx,
                p1.x,
                p1.y
            );
        }
    }

    function truncateTextToWidth(ctx, text, maxWidth) {
        const raw = String(text ?? '');
        if (maxWidth <= 0 || ctx.measureText(raw).width <= maxWidth) {
            return raw;
        }
        const ellipsis = '…';
        let lo = 0;
        let hi = raw.length;
        while (lo < hi) {
            const mid = Math.ceil((lo + hi) / 2);
            if (ctx.measureText(raw.slice(0, mid) + ellipsis).width <= maxWidth) {
                lo = mid;
            } else {
                hi = mid - 1;
            }
        }
        return lo > 0 ? raw.slice(0, lo) + ellipsis : ellipsis;
    }

    function wrapTextLines(ctx, text, maxWidth) {
        const raw = String(text ?? '').trim();
        if (!raw) return [];
        if (maxWidth <= 0 || ctx.measureText(raw).width <= maxWidth) {
            return [raw];
        }
        const words = raw.split(/\s+/);
        const lines = [];
        let current = '';
        for (let i = 0; i < words.length; i++) {
            const candidate = current ? `${current} ${words[i]}` : words[i];
            if (ctx.measureText(candidate).width <= maxWidth || !current) {
                current = candidate;
            } else {
                lines.push(current);
                current = words[i];
            }
        }
        if (current) lines.push(current);
        if (lines.length > 2) {
            return [lines[0], truncateTextToWidth(ctx, lines.slice(1).join(' '), maxWidth)];
        }
        return lines;
    }

    function selectTimeTickStride(positionedTicks, minGapPx) {
        const m = positionedTicks.length;
        if (m <= 1) return 1;
        const gap = typeof minGapPx === 'number' ? minGapPx : 8;
        for (let stride = 1; stride < m; stride++) {
            let fits = true;
            let prevRight = -Infinity;
            for (let i = 0; i < m; i += stride) {
                const t = positionedTicks[i];
                if (t.clampedX - t.halfW < prevRight + gap) {
                    fits = false;
                    break;
                }
                prevRight = t.clampedX + t.halfW;
            }
            if (fits) return stride;
        }
        return m;
    }

    class Chart {
        constructor(target, config) {
            const isCtx = target && typeof target.fillRect === 'function' && target.canvas;
            const canvas = isCtx ? target.canvas : target;
            const ctx = isCtx ? target : (canvas && typeof canvas.getContext === 'function' ? canvas.getContext('2d') : null);

            if (!canvas || !ctx) {
                throw new Error('Chart requires a canvas element or 2D rendering context');
            }

            if (canvas.__busygraphChart && typeof canvas.__busygraphChart.destroy === 'function') {
                canvas.__busygraphChart.destroy();
            }

            this.canvas = canvas;
            this.ctx = ctx;
            this.config = config || {};
            if (!this.config.data) {
                this.config.data = { labels: [], datasets: [] };
            }
            if (!this.config.options) {
                this.config.options = {};
            }
            this.data = this.config.data;
            this.options = this.config.options;

            this._hoverIndex = -1;
            this._externalHover = null;
            this._resolvedExternal = null;
            this._destroyed = false;
            this._lastLayout = null;
            this._baseCanvas = (typeof document !== 'undefined' && typeof document.createElement === 'function')
                ? document.createElement('canvas')
                : null;
            this._baseValid = false;
            this._lastViewport = null;
            this._resizeObserver = null;
            this._boundResize = null;

            if (this.canvas.style) {
                this.canvas.style.display = 'block';
                this.canvas.style.width = '100%';
                this.canvas.style.height = '100%';
            }

            this._boundMouseMove = (ev) => this._handlePointerMove(ev);
            this._boundMouseLeave = () => this._handlePointerLeave();
            this._boundKeyDown = (ev) => this._handleKeyDown(ev);
            this._boundBlur = () => this._handlePointerLeave();

            if (typeof this.canvas.addEventListener === 'function') {
                this.canvas.addEventListener('mousemove', this._boundMouseMove);
                this.canvas.addEventListener('mouseleave', this._boundMouseLeave);
                this.canvas.addEventListener('keydown', this._boundKeyDown);
                this.canvas.addEventListener('blur', this._boundBlur);
            }

            if (this.options.responsive !== false) {
                const observeTarget = this.canvas.parentElement || this.canvas;
                if (typeof ResizeObserver === 'function' && observeTarget) {
                    this._resizeObserver = new ResizeObserver(() => {
                        if (!this._destroyed) {
                            this._baseValid = false;
                            this._render();
                        }
                    });
                    this._resizeObserver.observe(observeTarget);
                } else if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
                    this._boundResize = () => {
                        if (!this._destroyed) {
                            this._baseValid = false;
                            this._render();
                        }
                    };
                    window.addEventListener('resize', this._boundResize);
                }
            }

            canvas.__busygraphChart = this;
            this._render();
        }

        getPlotFrame() {
            return (this._lastLayout && this._lastLayout.frame)
                ? Object.assign({}, this._lastLayout.frame)
                : null;
        }

        update(_mode) {
            if (this._destroyed) return;
            this.config.data = this.data;
            this.config.options = this.options;
            const labels = (this.data && Array.isArray(this.data.labels)) ? this.data.labels : [];
            if (this._hoverIndex >= labels.length) {
                this._hoverIndex = -1;
            }
            this._baseValid = false;
            this._render();
        }

        setExternalHover(targetOrNull) {
            if (this._destroyed) return;
            let nextTarget = null;
            if (typeof targetOrNull === 'number' && Number.isFinite(targetOrNull)) {
                nextTarget = { ts: targetOrNull, dayKey: formatLocalDayKeyFromUnix(targetOrNull) };
            } else if (targetOrNull && typeof targetOrNull === 'object') {
                const ts = typeof targetOrNull.ts === 'number' ? targetOrNull.ts : NaN;
                const dayKey = typeof targetOrNull.dayKey === 'string' && targetOrNull.dayKey
                    ? targetOrNull.dayKey
                    : formatLocalDayKeyFromUnix(ts);
                if (Number.isFinite(ts) || dayKey) {
                    nextTarget = {
                        ts,
                        dayKey,
                        minuteOfDay: typeof targetOrNull.minuteOfDay === 'number' ? targetOrNull.minuteOfDay : null,
                    };
                }
            }

            this._externalHover = nextTarget;
            const nextResolved = this._resolveExternalAgainstLayout(nextTarget, this._lastLayout);
            const prevResolved = this._resolvedExternal;

            const same =
                (prevResolved === null && nextResolved === null) ||
                (prevResolved !== null &&
                    nextResolved !== null &&
                    prevResolved.index === nextResolved.index &&
                    Math.abs(prevResolved.x - nextResolved.x) < 0.25);

            this._resolvedExternal = nextResolved;
            if (!same && this._hoverIndex === -1) {
                this._repaintOverlayOnly();
            }
        }

        destroy() {
            if (this._destroyed) return;
            this._destroyed = true;

            if (this._resizeObserver) {
                this._resizeObserver.disconnect();
                this._resizeObserver = null;
            }
            if (this._boundResize && typeof window !== 'undefined' && typeof window.removeEventListener === 'function') {
                window.removeEventListener('resize', this._boundResize);
                this._boundResize = null;
            }
            if (typeof this.canvas.removeEventListener === 'function') {
                this.canvas.removeEventListener('mousemove', this._boundMouseMove);
                this.canvas.removeEventListener('mouseleave', this._boundMouseLeave);
                this.canvas.removeEventListener('keydown', this._boundKeyDown);
                this.canvas.removeEventListener('blur', this._boundBlur);
            }
            if (this.canvas.__busygraphChart === this) {
                delete this.canvas.__busygraphChart;
            }
            this._baseCanvas = null;
            this._baseValid = false;
            if (this.ctx && typeof this.ctx.clearRect === 'function') {
                this.ctx.setTransform(1, 0, 0, 1, 0, 0);
                this.ctx.clearRect(0, 0, this.canvas.width || 0, this.canvas.height || 0);
            }
        }

        _measureViewport() {
            let cssW = 0;
            let cssH = 0;

            if (typeof this.canvas.getBoundingClientRect === 'function') {
                const rect = this.canvas.getBoundingClientRect();
                if (rect && rect.width > 0 && rect.height > 0) {
                    cssW = rect.width;
                    cssH = rect.height;
                }
            }

            if ((cssW <= 0 || cssH <= 0) && this.canvas.parentElement) {
                cssW = cssW || this.canvas.parentElement.clientWidth || 0;
                cssH = cssH || this.canvas.parentElement.clientHeight || 0;
            }

            if (cssW <= 0) cssW = this.canvas.clientWidth || this.canvas.width || 400;
            if (cssH <= 0) cssH = this.canvas.clientHeight || this.canvas.height || 200;

            const dpr = (typeof window !== 'undefined' && window.devicePixelRatio > 0)
                ? window.devicePixelRatio
                : 1;

            const pixelW = Math.max(1, Math.round(cssW * dpr));
            const pixelH = Math.max(1, Math.round(cssH * dpr));

            if (this.canvas.width !== pixelW) {
                this.canvas.width = pixelW;
                this._baseValid = false;
            }
            if (this.canvas.height !== pixelH) {
                this.canvas.height = pixelH;
                this._baseValid = false;
            }

            this._lastViewport = { cssW, cssH, dpr, pixelW, pixelH };
            return this._lastViewport;
        }

        _resolveStyle() {
            const scales = (this.options && this.options.scales) || {};
            const xScale = scales.x || {};
            const yScale = scales.y || {};
            const xTicks = xScale.ticks || {};
            const yTicks = yScale.ticks || {};
            const xFontSize = (xTicks.font && xTicks.font.size) || 11;
            const yFontSize = (yTicks.font && yTicks.font.size) || 11;
            const plugins = (this.options && this.options.plugins) || {};
            const layoutOpts = (this.options && this.options.layout) || {};
            const rawEmptyText = typeof plugins.emptyText === 'string' ? plugins.emptyText.trim() : '';
            const tooltip = plugins.tooltip || {};
            const syncHover = plugins.syncHover || {};

            const fixedPadLeft = Number(layoutOpts.fixedPadLeft ?? (this.options && this.options.fixedPadLeft)) || 0;
            const fixedPadRight = Number(layoutOpts.fixedPadRight ?? (this.options && this.options.fixedPadRight)) || 0;

            return {
                xTickColor: xTicks.color || '#55657a',
                yTickColor: yTicks.color || '#55657a',
                xTickCallback: typeof xTicks.callback === 'function' ? xTicks.callback : null,
                yTickCallback: typeof yTicks.callback === 'function' ? yTicks.callback : null,
                xGridColor: (xScale.grid && xScale.grid.color) || 'rgba(93, 108, 130, 0.18)',
                yGridColor: (yScale.grid && yScale.grid.color) || 'rgba(93, 108, 130, 0.18)',
                xBorderColor: (xScale.border && xScale.border.color) || (xScale.grid && xScale.grid.color) || 'rgba(93, 108, 130, 0.18)',
                yBorderColor: (yScale.border && yScale.border.color) || (yScale.grid && yScale.grid.color) || 'rgba(93, 108, 130, 0.18)',
                xMaxTicksLimit: xTicks.maxTicksLimit || 0,
                yMaxTicksLimit: yTicks.maxTicksLimit || 0,
                xFontSize: xFontSize,
                yFontSize: yFontSize,
                fixedPadLeft: fixedPadLeft > 0 ? fixedPadLeft : 0,
                fixedPadRight: fixedPadRight > 0 ? fixedPadRight : 0,
                emptyText: rawEmptyText,
                tooltip: tooltip,
                syncLineColor: syncHover.lineColor || tooltip.titleColor || '#0f1724',
                syncHaloColor: syncHover.haloColor || tooltip.backgroundColor || '#ffffff',
            };
        }

        _resolveTimeScale() {
            const ts = this.options && this.options.timeScale;
            if (!ts || typeof ts !== 'object') return null;
            if (ts.isDaySlots && Number(ts.totalSlots) > 0) {
                return ts;
            }
            if (Number.isFinite(ts.domainStart) && Number.isFinite(ts.domainEnd) && ts.domainEnd > ts.domainStart) {
                return ts;
            }
            return null;
        }

        _render() {
            if (this._destroyed) return;
            const vp = this._measureViewport();
            const { cssW, cssH, dpr, pixelW, pixelH } = vp;

            const labels = (this.data && Array.isArray(this.data.labels)) ? this.data.labels : [];
            const datasets = (this.data && Array.isArray(this.data.datasets)) ? this.data.datasets : [];
            const dataset = datasets[0] || { label: '', data: [] };
            const rawValues = Array.isArray(dataset.data) ? dataset.data : [];
            const count = labels.length;
            const values = new Array(count);
            let allZero = true;
            for (let i = 0; i < count; i++) {
                const v = Number(rawValues[i]);
                const clean = Number.isFinite(v) ? Math.max(0, v) : 0;
                values[i] = clean;
                if (clean > 0) allZero = false;
            }

            const chartType = (this.config && this.config.type) || 'line';
            const isHorizontal = chartType === 'bar' && Boolean(this.options && this.options.indexAxis === 'y');
            const style = this._resolveStyle();
            const timeScale = isHorizontal ? null : this._resolveTimeScale();

            // Non-timeScale charts keep exact empty-state box behavior (mini.html, Top Keys, Call Time by App).
            if (!timeScale && style.emptyText && (count === 0 || allZero)) {
                this._hoverIndex = -1;
                this._resolvedExternal = null;
                this._baseValid = false;
                const ctx = this.ctx;
                ctx.setTransform(1, 0, 0, 1, 0, 0);
                ctx.scale(dpr, dpr);
                ctx.clearRect(0, 0, cssW, cssH);
                this._renderEmptyState(ctx, cssW, cssH, chartType, isHorizontal, style);
                return;
            }

            let drawCtx = this.ctx;
            const useBaseBuffer = Boolean(this._baseCanvas && typeof this._baseCanvas.getContext === 'function');
            if (useBaseBuffer) {
                if (this._baseCanvas.width !== pixelW) this._baseCanvas.width = pixelW;
                if (this._baseCanvas.height !== pixelH) this._baseCanvas.height = pixelH;
                drawCtx = this._baseCanvas.getContext('2d');
            }

            drawCtx.setTransform(1, 0, 0, 1, 0, 0);
            drawCtx.clearRect(0, 0, pixelW, pixelH);
            drawCtx.scale(dpr, dpr);

            if (isHorizontal) {
                this._renderHorizontalBarBase(drawCtx, cssW, cssH, labels, values, dataset, style);
            } else if (chartType === 'bar') {
                this._renderVerticalBarBase(drawCtx, cssW, cssH, labels, values, allZero, dataset, style, timeScale);
            } else {
                this._renderLineBase(drawCtx, cssW, cssH, labels, values, allZero, dataset, style, timeScale);
            }

            this._baseValid = useBaseBuffer;
            this._resolvedExternal = this._resolveExternalAgainstLayout(this._externalHover, this._lastLayout);
            this._paintComposite(vp);
        }

        _repaintOverlayOnly() {
            if (this._destroyed) return;
            if (!this._baseValid || !this._lastViewport || !this._lastLayout) {
                this._render();
                return;
            }
            this._paintComposite(this._lastViewport);
        }

        _paintComposite(vp) {
            const { cssW, cssH, dpr, pixelW, pixelH } = vp;
            const ctx = this.ctx;
            if (this._baseValid && this._baseCanvas) {
                ctx.setTransform(1, 0, 0, 1, 0, 0);
                ctx.clearRect(0, 0, pixelW, pixelH);
                ctx.drawImage(this._baseCanvas, 0, 0);
                ctx.scale(dpr, dpr);
            }
            if (!this._lastLayout || this._lastLayout.isEmpty) return;
            this._drawInteractiveOverlay(ctx, cssW, cssH, this._lastLayout);
        }

        _renderEmptyState(ctx, cssW, cssH, chartType, isHorizontal, style) {
            const plotLeft = 8;
            const plotTop = 6;
            const plotW = Math.max(20, cssW - 16);
            const plotH = Math.max(20, cssH - 12);
            const frame = {
                plotLeft,
                plotTop,
                plotRight: plotLeft + plotW,
                plotBottom: plotTop + plotH,
                plotW,
                plotH,
            };

            ctx.save();
            ctx.strokeStyle = style.yGridColor;
            ctx.lineWidth = 1;
            if (typeof ctx.setLineDash === 'function') {
                ctx.setLineDash([4, 4]);
            }
            drawRoundedRect(
                ctx,
                Math.round(plotLeft) + 0.5,
                Math.round(plotTop) + 0.5,
                Math.max(1, Math.round(plotW) - 1),
                Math.max(1, Math.round(plotH) - 1),
                6,
                6,
                6,
                6
            );
            ctx.stroke();
            if (typeof ctx.setLineDash === 'function') {
                ctx.setLineDash([]);
            }

            ctx.font = `500 12px ${DEFAULT_FONT_FAMILY}`;
            ctx.fillStyle = style.yTickColor;
            ctx.textAlign = 'center';
            ctx.textBaseline = 'middle';

            const lines = wrapTextLines(ctx, style.emptyText, Math.max(40, plotW - 28));
            const lineHeight = 17;
            const startY = plotTop + plotH / 2 - ((lines.length - 1) * lineHeight) / 2;
            for (let i = 0; i < lines.length; i++) {
                ctx.fillText(lines[i], plotLeft + plotW / 2, startY + i * lineHeight);
            }
            ctx.restore();

            this._lastLayout = {
                type: chartType,
                isHorizontal,
                isEmpty: true,
                frame,
                points: [],
                bars: [],
            };
        }

        _drawInPlotEmptyNote(ctx, frame, style) {
            if (!style.emptyText) return;
            ctx.save();
            ctx.font = `500 12px ${DEFAULT_FONT_FAMILY}`;
            ctx.fillStyle = style.yTickColor;
            ctx.textAlign = 'center';
            ctx.textBaseline = 'middle';
            const lines = wrapTextLines(ctx, style.emptyText, Math.max(40, frame.plotW - 28));
            const lineHeight = 17;
            const startY = frame.plotTop + frame.plotH / 2 - ((lines.length - 1) * lineHeight) / 2;
            for (let i = 0; i < lines.length; i++) {
                ctx.fillText(lines[i], frame.plotLeft + frame.plotW / 2, startY + i * lineHeight);
            }
            ctx.restore();
        }

        _formatCategoryX(labels, idx, style) {
            const raw = labels[idx];
            if (style.xTickCallback) {
                return String(style.xTickCallback(raw, idx, labels) ?? '');
            }
            return String(raw ?? '');
        }

        _selectCategoryIndices(ctx, labels, plotW, fontSize, maxTicksLimit, xPositions, style) {
            const n = labels.length;
            if (n === 0) return [];

            ctx.font = `${fontSize}px ${DEFAULT_FONT_FAMILY}`;
            let maxLabelW = 0;
            const sampleStep = Math.max(1, Math.floor(n / 24));
            for (let i = 0; i < n; i += sampleStep) {
                const w = ctx.measureText(this._formatCategoryX(labels, i, style)).width;
                if (w > maxLabelW) maxLabelW = w;
            }
            const lastW = ctx.measureText(this._formatCategoryX(labels, n - 1, style)).width;
            if (lastW > maxLabelW) maxLabelW = lastW;

            const minSpacing = Math.max(24, maxLabelW + 14);
            const maxBySpace = Math.max(1, Math.floor(plotW / minSpacing));
            const allowed = maxTicksLimit > 0 ? Math.min(maxTicksLimit, maxBySpace) : maxBySpace;
            const targetCount = Math.max(1, Math.min(n, allowed));
            const step = Math.max(1, Math.ceil(n / targetCount));

            const indices = [];
            let lastRight = -Infinity;
            for (let i = 0; i < n; i += step) {
                const labelText = this._formatCategoryX(labels, i, style);
                const halfW = ctx.measureText(labelText).width / 2;
                const cx = xPositions[i];
                if (cx - halfW >= lastRight + 8) {
                    indices.push(i);
                    lastRight = cx + halfW;
                }
            }
            return indices;
        }

        _drawCartesianFrame(ctx, cssW, cssH, yScaleInfo, style) {
            ctx.font = `${style.yFontSize}px ${DEFAULT_FONT_FAMILY}`;
            let maxYWidth = 0;
            const tickStrings = yScaleInfo.ticks.map((val, idx) =>
                style.yTickCallback
                    ? String(style.yTickCallback(val, idx, yScaleInfo.ticks) ?? '')
                    : formatNumber(val)
            );
            for (let i = 0; i < tickStrings.length; i++) {
                const w = ctx.measureText(tickStrings[i]).width;
                if (w > maxYWidth) maxYWidth = w;
            }

            const padTop = 10;
            const padRight = style.fixedPadRight > 0 ? style.fixedPadRight : 12;
            const padBottom = Math.max(22, style.xFontSize + 12);
            const padLeft = style.fixedPadLeft > 0
                ? Math.max(style.fixedPadLeft, Math.ceil(maxYWidth) + 10)
                : (Math.ceil(maxYWidth) + 12);

            const plotLeft = padLeft;
            const plotTop = padTop;
            const plotW = Math.max(20, cssW - padLeft - padRight);
            const plotH = Math.max(20, cssH - padTop - padBottom);
            const plotRight = plotLeft + plotW;
            const plotBottom = plotTop + plotH;

            // Horizontal gridlines & Y ticks
            ctx.lineWidth = 1;
            ctx.textAlign = 'right';
            ctx.textBaseline = 'middle';
            ctx.font = `${style.yFontSize}px ${DEFAULT_FONT_FAMILY}`;

            for (let i = 0; i < yScaleInfo.ticks.length; i++) {
                const val = yScaleInfo.ticks[i];
                const ratio = yScaleInfo.max > 0 ? val / yScaleInfo.max : 0;
                const y = plotBottom - ratio * plotH;
                const crispY = Math.round(y) + 0.5;

                ctx.strokeStyle = i === 0 ? style.xBorderColor : style.yGridColor;
                ctx.beginPath();
                ctx.moveTo(plotLeft, crispY);
                ctx.lineTo(plotRight, crispY);
                ctx.stroke();

                ctx.fillStyle = style.yTickColor;
                ctx.fillText(tickStrings[i], plotLeft - 7, y);
            }

            // Left Y border
            ctx.strokeStyle = style.yBorderColor;
            ctx.beginPath();
            ctx.moveTo(Math.round(plotLeft) + 0.5, plotTop);
            ctx.lineTo(Math.round(plotLeft) + 0.5, plotBottom);
            ctx.stroke();

            return { plotLeft, plotTop, plotRight, plotBottom, plotW, plotH };
        }

        _drawXLabelsAndGrid(ctx, cssW, labels, indices, xPositions, frame, style) {
            ctx.font = `${style.xFontSize}px ${DEFAULT_FONT_FAMILY}`;
            ctx.textBaseline = 'top';

            for (let k = 0; k < indices.length; k++) {
                const idx = indices[k];
                const x = xPositions[idx];
                const crispX = Math.round(x) + 0.5;

                ctx.strokeStyle = style.xGridColor;
                ctx.lineWidth = 1;
                ctx.beginPath();
                ctx.moveTo(crispX, frame.plotTop);
                ctx.lineTo(crispX, frame.plotBottom);
                ctx.stroke();

                const text = this._formatCategoryX(labels, idx, style);
                const halfW = ctx.measureText(text).width / 2;
                const clampedX = clamp(x, halfW + 2, cssW - halfW - 2);

                ctx.fillStyle = style.xTickColor;
                ctx.textAlign = 'center';
                ctx.fillText(text, clampedX, frame.plotBottom + 6);
            }
        }

        _drawTimeScaleTicks(ctx, cssW, frame, timeScale, style) {
            const rawTicks = Array.isArray(timeScale.ticks) ? timeScale.ticks : [];
            if (rawTicks.length === 0) return [];

            ctx.font = `${style.xFontSize}px ${DEFAULT_FONT_FAMILY}`;
            ctx.textBaseline = 'top';

            const span = Math.max(1e-6, (timeScale.domainEnd || 0) - (timeScale.domainStart || 0));
            const positioned = [];

            for (let i = 0; i < rawTicks.length; i++) {
                const tk = rawTicks[i];
                if (!tk) continue;
                let frac;
                if (typeof tk.frac === 'number' && Number.isFinite(tk.frac)) {
                    frac = tk.frac;
                } else if (typeof tk.ts === 'number' && Number.isFinite(tk.ts)) {
                    frac = (tk.ts - timeScale.domainStart) / span;
                } else {
                    continue;
                }
                if (frac < -1e-6 || frac > 1 + 1e-6) continue;
                const x = frame.plotLeft + clamp(frac, 0, 1) * frame.plotW;
                const text = String(tk.label ?? '');
                const halfW = ctx.measureText(text).width / 2;
                const clampedX = clamp(x, halfW + 2, cssW - halfW - 2);
                positioned.push({ x, clampedX, halfW, text, ts: tk.ts, frac });
            }

            const stride = selectTimeTickStride(positioned, 8);
            const drawn = [];
            for (let i = 0; i < positioned.length; i += stride) {
                const t = positioned[i];
                const crispX = Math.round(t.x) + 0.5;

                ctx.strokeStyle = style.xGridColor;
                ctx.lineWidth = 1;
                ctx.beginPath();
                ctx.moveTo(crispX, frame.plotTop);
                ctx.lineTo(crispX, frame.plotBottom);
                ctx.stroke();

                ctx.fillStyle = style.xTickColor;
                ctx.textAlign = 'center';
                ctx.fillText(t.text, t.clampedX, frame.plotBottom + 6);
                drawn.push(t);
            }
            return drawn;
        }

        _computeTimeScaleItemSlot(i, frame, timeScale) {
            const timestamps = Array.isArray(timeScale.timestamps) ? timeScale.timestamps : [];
            const bucketEnds = Array.isArray(timeScale.bucketEnds) ? timeScale.bucketEnds : [];
            const dayKeys = Array.isArray(timeScale.dayKeys) ? timeScale.dayKeys : [];
            const rawStart = Number(timestamps[i]);
            const rawEnd = Number(bucketEnds[i]);
            const dayKey = dayKeys[i] ? String(dayKeys[i]) : formatLocalDayKeyFromUnix(rawStart);

            if (timeScale.isDaySlots && Number(timeScale.totalSlots) > 0) {
                const slotFracs = Array.isArray(timeScale.slotFracs) ? timeScale.slotFracs : null;
                const sf = slotFracs && slotFracs[i] ? slotFracs[i] : null;
                if (!sf || !(sf.f1 > sf.f0) || sf.f1 <= 0 || sf.f0 >= 1) {
                    return { visible: false, x0: frame.plotLeft, x1: frame.plotLeft, cx: frame.plotLeft, tStart: rawStart, tEnd: rawEnd, tsMid: rawStart, dayKey };
                }
                const f0 = clamp(sf.f0, 0, 1);
                const f1 = clamp(sf.f1, 0, 1);
                const x0 = frame.plotLeft + f0 * frame.plotW;
                const x1 = frame.plotLeft + f1 * frame.plotW;
                const cx = (x0 + x1) * 0.5;
                const tsMid = Number.isFinite(rawStart) && Number.isFinite(rawEnd) ? (rawStart + rawEnd) * 0.5 : rawStart;
                return { visible: true, x0, x1, cx, tStart: rawStart, tEnd: rawEnd, tsMid, dayKey };
            }

            const span = Math.max(1e-6, timeScale.domainEnd - timeScale.domainStart);
            if (!Number.isFinite(rawStart) || !Number.isFinite(rawEnd) || rawEnd <= timeScale.domainStart || rawStart >= timeScale.domainEnd) {
                return { visible: false, x0: frame.plotLeft, x1: frame.plotLeft, cx: frame.plotLeft, tStart: rawStart, tEnd: rawEnd, tsMid: rawStart, dayKey };
            }

            const t0 = clamp(rawStart, timeScale.domainStart, timeScale.domainEnd);
            const t1 = clamp(rawEnd, timeScale.domainStart, timeScale.domainEnd);
            const x0 = frame.plotLeft + ((t0 - timeScale.domainStart) / span) * frame.plotW;
            const x1 = frame.plotLeft + ((t1 - timeScale.domainStart) / span) * frame.plotW;
            const cx = (x0 + x1) * 0.5;
            const tsMid = (t0 + t1) * 0.5;
            return { visible: x1 > x0, x0, x1, cx, tStart: rawStart, tEnd: rawEnd, tsMid, dayKey };
        }

        _renderLineBase(ctx, cssW, cssH, labels, values, allZero, dataset, style, timeScale) {
            const targetYTicks = clamp(Math.floor(cssH / 38), 3, 6);
            const yScale = computeNiceScale(values, style.yMaxTicksLimit || targetYTicks);
            const frame = this._drawCartesianFrame(ctx, cssW, cssH, yScale, style);
            const n = labels.length;

            const points = new Array(n);
            const xPositions = new Array(n);
            let visibleXIndices = [];
            let drawnTimeTicks = [];

            if (timeScale) {
                for (let i = 0; i < n; i++) {
                    const slot = this._computeTimeScaleItemSlot(i, frame, timeScale);
                    const y = frame.plotBottom - (values[i] / yScale.max) * frame.plotH;
                    xPositions[i] = slot.cx;
                    points[i] = {
                        x: slot.cx,
                        cx: slot.cx,
                        x0: slot.x0,
                        x1: slot.x1,
                        y,
                        value: values[i],
                        label: labels[i],
                        visible: slot.visible,
                        tStart: slot.tStart,
                        tEnd: slot.tEnd,
                        tsMid: slot.tsMid,
                        dayKey: slot.dayKey,
                    };
                }
                drawnTimeTicks = this._drawTimeScaleTicks(ctx, cssW, frame, timeScale, style);
            } else {
                for (let i = 0; i < n; i++) {
                    const x = n === 1
                        ? frame.plotLeft + frame.plotW / 2
                        : frame.plotLeft + (i / (n - 1)) * frame.plotW;
                    const y = frame.plotBottom - (values[i] / yScale.max) * frame.plotH;
                    xPositions[i] = x;
                    points[i] = { x, cx: x, x0: x, x1: x, y, value: values[i], label: labels[i], visible: true };
                }
                visibleXIndices = this._selectCategoryIndices(
                    ctx,
                    labels,
                    frame.plotW,
                    style.xFontSize,
                    style.xMaxTicksLimit,
                    xPositions,
                    style
                );
                this._drawXLabelsAndGrid(ctx, cssW, labels, visibleXIndices, xPositions, frame, style);
            }

            if (timeScale && (n === 0 || allZero)) {
                this._drawInPlotEmptyNote(ctx, frame, style);
            } else if (n > 0) {
                const visiblePts = timeScale ? points.filter((p) => p.visible) : points;
                const tension = typeof dataset.tension === 'number' ? dataset.tension : 0.25;
                const strokeColor = dataset.borderColor || '#2563eb';
                const fillColor = dataset.backgroundColor || 'rgba(37, 99, 235, 0.14)';
                const lineWidth = dataset.borderWidth || 2;

                ctx.save();
                ctx.beginPath();
                ctx.rect(frame.plotLeft, frame.plotTop - 2, frame.plotW, frame.plotH + 4);
                ctx.clip();

                if (dataset.fill && visiblePts.length >= 2) {
                    ctx.beginPath();
                    traceMonotonePath(ctx, visiblePts, tension);
                    ctx.lineTo(visiblePts[visiblePts.length - 1].x, frame.plotBottom);
                    ctx.lineTo(visiblePts[0].x, frame.plotBottom);
                    ctx.closePath();
                    ctx.fillStyle = fillColor;
                    ctx.fill();
                }

                if (visiblePts.length >= 2) {
                    ctx.beginPath();
                    traceMonotonePath(ctx, visiblePts, tension);
                    ctx.strokeStyle = strokeColor;
                    ctx.lineWidth = lineWidth;
                    ctx.lineJoin = 'round';
                    ctx.lineCap = 'round';
                    ctx.stroke();
                }
                ctx.restore();

                const baseRadius = typeof dataset.pointRadius === 'number'
                    ? dataset.pointRadius
                    : (visiblePts.length === 1 ? 3 : 0);
                if (baseRadius > 0 || visiblePts.length === 1) {
                    const r = Math.max(baseRadius, visiblePts.length === 1 ? 3 : 0);
                    ctx.fillStyle = dataset.pointBackgroundColor || strokeColor;
                    for (let i = 0; i < visiblePts.length; i++) {
                        ctx.beginPath();
                        ctx.arc(visiblePts[i].x, visiblePts[i].y, r, 0, Math.PI * 2);
                        ctx.fill();
                    }
                }
            }

            this._lastLayout = {
                type: 'line',
                isHorizontal: false,
                isEmpty: false,
                yMin: 0,
                yMax: yScale.max,
                frame,
                points,
                dataset,
                style,
                timeScale,
                drawnTimeTicks,
                visibleXIndices,
            };
        }

        _renderVerticalBarBase(ctx, cssW, cssH, labels, values, allZero, dataset, style, timeScale) {
            const targetYTicks = clamp(Math.floor(cssH / 38), 3, 6);
            const yScale = computeNiceScale(values, style.yMaxTicksLimit || targetYTicks);
            const frame = this._drawCartesianFrame(ctx, cssW, cssH, yScale, style);
            const n = labels.length;

            const slotW = n > 0 ? frame.plotW / n : frame.plotW;
            const xPositions = new Array(n);
            const bars = new Array(n);
            let visibleXIndices = [];
            let drawnTimeTicks = [];

            if (timeScale) {
                for (let i = 0; i < n; i++) {
                    const slot = this._computeTimeScaleItemSlot(i, frame, timeScale);
                    const val = values[i];
                    const barH = slot.visible ? (val / yScale.max) * frame.plotH : 0;
                    const slotSpan = Math.max(0, slot.x1 - slot.x0);
                    let barW = 0;
                    if (slot.visible) {
                        if (slotSpan > 6) {
                            const inset = Math.min(4.5, Math.max(0.8, slotSpan * 0.1));
                            barW = Math.max(2, slotSpan - inset * 2);
                        } else {
                            barW = Math.max(1, slotSpan - (slotSpan > 2.5 ? 0.65 : (slotSpan > 1.3 ? 0.25 : 0.1)));
                        }
                    }
                    const bx = clamp(slot.cx - barW / 2, frame.plotLeft, Math.max(frame.plotLeft, frame.plotRight - barW));
                    const by = frame.plotBottom - barH;
                    xPositions[i] = slot.cx;
                    bars[i] = {
                        x: bx,
                        y: by,
                        w: barW,
                        h: barH,
                        cx: slot.cx,
                        x0: slot.x0,
                        x1: slot.x1,
                        value: val,
                        label: labels[i],
                        visible: slot.visible,
                        tStart: slot.tStart,
                        tEnd: slot.tEnd,
                        tsMid: slot.tsMid,
                        dayKey: slot.dayKey,
                    };
                }
                drawnTimeTicks = this._drawTimeScaleTicks(ctx, cssW, frame, timeScale, style);
            } else {
                const defaultBarW = slotW > 6
                    ? Math.min(42, slotW * 0.72)
                    : Math.max(1, slotW - (slotW > 2.5 ? 0.8 : 0.2));
                for (let i = 0; i < n; i++) {
                    const cx = frame.plotLeft + (i + 0.5) * slotW;
                    const x0 = frame.plotLeft + i * slotW;
                    const x1 = x0 + slotW;
                    const val = values[i];
                    const barH = (val / yScale.max) * frame.plotH;
                    xPositions[i] = cx;
                    bars[i] = {
                        x: cx - defaultBarW / 2,
                        y: frame.plotBottom - barH,
                        w: defaultBarW,
                        h: barH,
                        cx,
                        x0,
                        x1,
                        value: val,
                        label: labels[i],
                        visible: true,
                    };
                }
                visibleXIndices = this._selectCategoryIndices(
                    ctx,
                    labels,
                    frame.plotW,
                    style.xFontSize,
                    style.xMaxTicksLimit,
                    xPositions,
                    style
                );
                this._drawXLabelsAndGrid(ctx, cssW, labels, visibleXIndices, xPositions, frame, style);
            }

            if (timeScale && (n === 0 || allZero)) {
                this._drawInPlotEmptyNote(ctx, frame, style);
            } else if (n > 0) {
                const fillColor = dataset.backgroundColor || '#2563eb';
                const borderColor = dataset.borderColor || '';
                const borderWidth = dataset.borderWidth || 0;
                const radius = dataset.borderRadius || 0;

                ctx.fillStyle = fillColor;
                for (let i = 0; i < n; i++) {
                    const b = bars[i];
                    if (!b.visible || b.h <= 0 || b.w <= 0) continue;

                    if (radius > 0 && b.w > 2.4 && b.h > 1.5) {
                        drawRoundedRect(ctx, b.x, b.y, b.w, b.h, radius, radius, 0, 0);
                        ctx.fillStyle = fillColor;
                        ctx.fill();
                        if (borderWidth > 0 && borderColor && borderColor !== fillColor && b.w >= 3) {
                            ctx.strokeStyle = borderColor;
                            ctx.lineWidth = borderWidth;
                            ctx.stroke();
                        }
                    } else {
                        ctx.fillStyle = fillColor;
                        ctx.fillRect(b.x, b.y, b.w, Math.max(1, b.h));
                    }
                }
            }

            this._lastLayout = {
                type: 'bar',
                isHorizontal: false,
                isEmpty: false,
                yMin: 0,
                yMax: yScale.max,
                slotW,
                frame,
                bars,
                dataset,
                style,
                timeScale,
                drawnTimeTicks,
                visibleXIndices,
            };
        }

        _renderHorizontalBarBase(ctx, cssW, cssH, labels, values, dataset, style) {
            const n = labels.length;
            const targetXTicks = clamp(Math.floor(cssW / 80), 3, 6);
            const xScale = computeNiceScale(values, style.xMaxTicksLimit || targetXTicks);

            ctx.font = `${style.yFontSize}px ${DEFAULT_FONT_FAMILY}`;
            let maxCatW = 0;
            const catLabels = new Array(n);
            for (let i = 0; i < n; i++) {
                catLabels[i] = style.yTickCallback
                    ? String(style.yTickCallback(labels[i], i, labels) ?? '')
                    : String(labels[i] ?? '');
                const w = ctx.measureText(catLabels[i]).width;
                if (w > maxCatW) maxCatW = w;
            }
            const maxLabelAllowance = Math.min(136, Math.max(48, Math.floor(cssW * 0.36)));
            const labelColW = Math.min(Math.ceil(maxCatW), maxLabelAllowance);

            const padTop = 8;
            const padRight = 14;
            const padBottom = Math.max(22, style.xFontSize + 12);
            const padLeft = labelColW + 12;

            const plotLeft = padLeft;
            const plotTop = padTop;
            const plotW = Math.max(20, cssW - padLeft - padRight);
            const plotH = Math.max(20, cssH - padTop - padBottom);
            const plotRight = plotLeft + plotW;
            const plotBottom = plotTop + plotH;
            const frame = { plotLeft, plotTop, plotRight, plotBottom, plotW, plotH };

            // Vertical numeric gridlines & X ticks starting strictly at 0
            ctx.font = `${style.xFontSize}px ${DEFAULT_FONT_FAMILY}`;
            ctx.textBaseline = 'top';
            for (let i = 0; i < xScale.ticks.length; i++) {
                const val = xScale.ticks[i];
                const ratio = xScale.max > 0 ? val / xScale.max : 0;
                const x = plotLeft + ratio * plotW;
                const crispX = Math.round(x) + 0.5;

                ctx.strokeStyle = i === 0 ? style.yBorderColor : style.xGridColor;
                ctx.lineWidth = 1;
                ctx.beginPath();
                ctx.moveTo(crispX, plotTop);
                ctx.lineTo(crispX, plotBottom);
                ctx.stroke();

                const text = style.xTickCallback
                    ? String(style.xTickCallback(val, i, xScale.ticks) ?? '')
                    : formatNumber(val);
                const halfW = ctx.measureText(text).width / 2;
                const clampedX = clamp(x, halfW + 2, cssW - halfW - 2);
                ctx.fillStyle = style.xTickColor;
                ctx.textAlign = 'center';
                ctx.fillText(text, clampedX, plotBottom + 6);
            }

            // Bottom X border
            ctx.strokeStyle = style.xBorderColor;
            ctx.beginPath();
            ctx.moveTo(plotLeft, Math.round(plotBottom) + 0.5);
            ctx.lineTo(plotRight, Math.round(plotBottom) + 0.5);
            ctx.stroke();

            const slotH = n > 0 ? plotH / n : plotH;
            const bars = new Array(n);
            const visibleYIndices = [];

            if (n > 0) {
                const fillColor = dataset.backgroundColor || '#2563eb';
                const borderColor = dataset.borderColor || '';
                const borderWidth = dataset.borderWidth || 0;
                const radius = dataset.borderRadius || 0;
                const barH = Math.min(22, Math.max(2, slotH * 0.66));
                const labelStep = Math.max(1, Math.ceil(n / Math.max(1, Math.floor(plotH / (style.yFontSize + 3)))));

                ctx.font = `${style.yFontSize}px ${DEFAULT_FONT_FAMILY}`;
                ctx.textAlign = 'right';
                ctx.textBaseline = 'middle';

                for (let i = 0; i < n; i++) {
                    const cy = plotTop + (i + 0.5) * slotH;
                    const val = values[i];
                    const barW = (val / xScale.max) * plotW;
                    const bx = plotLeft;
                    const by = cy - barH / 2;
                    bars[i] = { x: bx, y: by, w: barW, h: barH, cy, value: val, label: catLabels[i], visible: true };

                    if (i % labelStep === 0) {
                        visibleYIndices.push(i);
                        const displayLabel = truncateTextToWidth(ctx, catLabels[i], labelColW);
                        ctx.fillStyle = style.yTickColor;
                        ctx.fillText(displayLabel, plotLeft - 8, cy);
                    }

                    if (barW > 0) {
                        drawRoundedRect(ctx, bx, by, barW, barH, 0, radius, radius, 0);
                        ctx.fillStyle = fillColor;
                        ctx.fill();

                        if (borderWidth > 0 && borderColor && borderColor !== fillColor && barH >= 3) {
                            ctx.strokeStyle = borderColor;
                            ctx.lineWidth = borderWidth;
                            ctx.stroke();
                        }
                    }
                }
            }

            this._lastLayout = {
                type: 'bar',
                isHorizontal: true,
                isEmpty: false,
                xMin: 0,
                xMax: xScale.max,
                slotH,
                frame,
                bars,
                dataset,
                style,
                timeScale: null,
                visibleYIndices,
            };
        }

        _drawVerticalCrosshairBar(ctx, x, frame, style) {
            ctx.save();
            ctx.beginPath();
            ctx.moveTo(x, frame.plotTop);
            ctx.lineTo(x, frame.plotBottom);
            ctx.strokeStyle = style.syncHaloColor;
            ctx.globalAlpha = 0.68;
            ctx.lineWidth = 3.2;
            ctx.stroke();

            ctx.beginPath();
            ctx.moveTo(x, frame.plotTop);
            ctx.lineTo(x, frame.plotBottom);
            ctx.strokeStyle = style.syncLineColor;
            ctx.globalAlpha = 0.84;
            ctx.lineWidth = 1.5;
            ctx.stroke();
            ctx.restore();
        }

        _formatSeriesBody(seriesLabel, value, titleText, index, tooltipOpts) {
            if (typeof tooltipOpts.formatValue === 'function') {
                const customVal = String(tooltipOpts.formatValue(value, titleText, index) ?? '');
                if (
                    !seriesLabel ||
                    tooltipOpts.displaySeriesLabel === false ||
                    customVal.toLowerCase().startsWith(String(seriesLabel).toLowerCase())
                ) {
                    return customVal;
                }
                return `${seriesLabel}: ${customVal}`;
            }
            const formattedVal = formatNumber(value);
            return seriesLabel ? `${seriesLabel}: ${formattedVal}` : formattedVal;
        }

        _drawInlineSyncBadge(ctx, anchorX, frame, accentColor, seriesLabel, value, titleText, index, style) {
            const tooltipOpts = style.tooltip || {};
            const body = this._formatSeriesBody(seriesLabel, value, titleText, index, tooltipOpts);
            const fullText = titleText ? `${titleText} · ${body}` : body;

            ctx.save();
            ctx.font = `600 11px ${DEFAULT_FONT_FAMILY}`;
            const maxTextW = Math.max(48, frame.plotW - 34);
            const display = truncateTextToWidth(ctx, fullText, maxTextW);
            const textW = ctx.measureText(display).width;

            const padX = 7;
            const dotSpace = 11;
            const badgeW = Math.ceil(textW + padX * 2 + dotSpace);
            const badgeH = 20;
            const badgeY = frame.plotTop + 4;

            let badgeX = anchorX + 8;
            if (badgeX + badgeW > frame.plotRight - 4) {
                badgeX = anchorX - badgeW - 8;
            }
            badgeX = clamp(badgeX, frame.plotLeft + 4, Math.max(frame.plotLeft + 4, frame.plotRight - badgeW - 4));

            drawRoundedRect(ctx, badgeX, badgeY, badgeW, badgeH, 5, 5, 5, 5);
            ctx.fillStyle = tooltipOpts.backgroundColor || '#ffffff';
            ctx.globalAlpha = 0.94;
            ctx.fill();
            ctx.globalAlpha = 1;
            ctx.strokeStyle = tooltipOpts.borderColor || '#d6dde8';
            ctx.lineWidth = 1;
            ctx.stroke();

            ctx.beginPath();
            ctx.arc(badgeX + padX + 3, badgeY + badgeH / 2, 3, 0, Math.PI * 2);
            ctx.fillStyle = accentColor || '#2563eb';
            ctx.fill();

            ctx.fillStyle = tooltipOpts.titleColor || '#121923';
            ctx.textAlign = 'left';
            ctx.textBaseline = 'middle';
            ctx.fillText(display, badgeX + padX + dotSpace, badgeY + badgeH / 2 + 0.5);
            ctx.restore();
        }

        _drawInteractiveOverlay(ctx, cssW, cssH, layout) {
            const { frame, dataset, style } = layout;

            if (layout.isHorizontal) {
                const n = layout.bars.length;
                if (this._hoverIndex >= 0 && this._hoverIndex < n) {
                    const hb = layout.bars[this._hoverIndex];
                    const radius = dataset.borderRadius || 0;
                    ctx.save();
                    ctx.fillStyle = style.yGridColor;
                    ctx.fillRect(frame.plotLeft, frame.plotTop + this._hoverIndex * layout.slotH, frame.plotW, layout.slotH);
                    if (hb.w > 0) {
                        drawRoundedRect(ctx, hb.x, hb.y, hb.w, hb.h, 0, radius, radius, 0);
                        ctx.fillStyle = dataset.backgroundColor || '#2563eb';
                        ctx.fill();
                        ctx.globalAlpha = 0.22;
                        ctx.fillStyle = dataset.borderColor || '#ffffff';
                        ctx.fill();
                    }
                    ctx.restore();
                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        Math.min(frame.plotRight - 8, hb.x + hb.w + 8),
                        hb.cy - 8,
                        hb.label,
                        dataset.label,
                        hb.value,
                        this._hoverIndex,
                        style.tooltip
                    );
                }
                return;
            }

            const items = layout.type === 'bar' ? layout.bars : layout.points;
            const n = Array.isArray(items) ? items.length : 0;
            const accent = dataset.borderColor || dataset.backgroundColor || '#2563eb';

            // 1. Direct hover on this chart
            if (this._hoverIndex >= 0 && this._hoverIndex < n) {
                const item = items[this._hoverIndex];
                if (!item || item.visible === false) return;
                const cx = typeof item.cx === 'number' ? item.cx : item.x;

                this._drawVerticalCrosshairBar(ctx, cx, frame, style);

                if (layout.type === 'bar') {
                    this._drawHighlightedVerticalBar(ctx, item, frame, dataset, style, cx);
                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        cx,
                        Math.min(item.y, frame.plotBottom - 6) - 8,
                        item.label,
                        dataset.label,
                        item.value,
                        this._hoverIndex,
                        style.tooltip
                    );
                } else {
                    const hoverR = dataset.pointHoverRadius || 4;
                    ctx.save();
                    ctx.beginPath();
                    ctx.arc(item.x, item.y, hoverR, 0, Math.PI * 2);
                    ctx.fillStyle = dataset.pointBackgroundColor || accent;
                    ctx.fill();
                    ctx.lineWidth = 2;
                    ctx.strokeStyle = style.tooltip.backgroundColor || '#ffffff';
                    ctx.stroke();
                    ctx.restore();

                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        item.x,
                        item.y - 10,
                        item.label,
                        dataset.label,
                        item.value,
                        this._hoverIndex,
                        style.tooltip
                    );
                }
                return;
            }

            // 2. External synchronized hover from peer time-series chart / heatmap
            if (this._resolvedExternal) {
                const ext = this._resolvedExternal;
                this._drawVerticalCrosshairBar(ctx, ext.x, frame, style);

                const item = ext.index >= 0 && ext.index < n ? items[ext.index] : null;
                if (item && item.visible !== false) {
                    if (layout.type === 'bar') {
                        this._drawHighlightedVerticalBar(ctx, item, frame, dataset, style, ext.x);
                    } else {
                        const hoverR = dataset.pointHoverRadius || 4;
                        ctx.save();
                        ctx.beginPath();
                        ctx.arc(item.x, item.y, hoverR, 0, Math.PI * 2);
                        ctx.fillStyle = dataset.pointBackgroundColor || accent;
                        ctx.fill();
                        ctx.lineWidth = 2;
                        ctx.strokeStyle = style.tooltip.backgroundColor || '#ffffff';
                        ctx.stroke();
                        ctx.restore();
                    }
                    this._drawInlineSyncBadge(
                        ctx,
                        ext.x,
                        frame,
                        accent,
                        dataset.label,
                        item.value,
                        item.label,
                        ext.index,
                        style
                    );
                } else {
                    this._drawInlineSyncBadge(
                        ctx,
                        ext.x,
                        frame,
                        accent,
                        dataset.label,
                        0,
                        ext.fallbackLabel || '',
                        -1,
                        style
                    );
                }
            }
        }

        _drawHighlightedVerticalBar(ctx, hb, frame, dataset, style, anchorX) {
            const accent = dataset.backgroundColor || dataset.borderColor || '#2563eb';
            const radius = dataset.borderRadius || 0;
            ctx.save();
            if (hb.h > 0 && hb.w > 0) {
                if (radius > 0 && hb.w > 2.4 && hb.h > 1.5) {
                    drawRoundedRect(ctx, hb.x, hb.y, hb.w, hb.h, radius, radius, 0, 0);
                    ctx.globalAlpha = 0.24;
                    ctx.fillStyle = '#ffffff';
                    ctx.fill();
                    ctx.globalAlpha = 0.9;
                    ctx.strokeStyle = style.syncLineColor;
                    ctx.lineWidth = 1.25;
                    ctx.stroke();
                } else {
                    ctx.fillStyle = style.syncLineColor;
                    ctx.globalAlpha = 0.85;
                    ctx.fillRect(hb.x - 0.5, hb.y, Math.max(2, hb.w + 1), Math.min(3, hb.h));
                }
            }
            const dotX = typeof anchorX === 'number'
                ? clamp(anchorX, Math.min(hb.x0, hb.x1), Math.max(hb.x0, hb.x1))
                : hb.cx;
            const dotY = hb.h > 0 ? hb.y : frame.plotBottom;
            ctx.globalAlpha = 1;
            ctx.beginPath();
            ctx.arc(dotX, dotY, 3.2, 0, Math.PI * 2);
            ctx.fillStyle = accent;
            ctx.fill();
            ctx.lineWidth = 1.5;
            ctx.strokeStyle = style.tooltip.backgroundColor || '#ffffff';
            ctx.stroke();
            ctx.restore();
        }

        _resolveExternalAgainstLayout(extTarget, layout) {
            if (!extTarget || !layout || layout.isEmpty || layout.isHorizontal || !layout.timeScale) {
                return null;
            }
            const tsCfg = layout.timeScale;
            const frame = layout.frame;
            const items = layout.type === 'bar' ? layout.bars : layout.points;
            const n = Array.isArray(items) ? items.length : 0;

            if (tsCfg.isDaySlots && Number(tsCfg.totalSlots) > 0) {
                const targetDay = extTarget.dayKey || formatLocalDayKeyFromUnix(extTarget.ts);
                if (!targetDay) return null;
                let slotIdx = -1;
                if (tsCfg.dayIndexMap && typeof tsCfg.dayIndexMap.get === 'function') {
                    const found = tsCfg.dayIndexMap.get(targetDay);
                    if (typeof found === 'number') slotIdx = found;
                } else if (Array.isArray(tsCfg.allDayKeys)) {
                    slotIdx = tsCfg.allDayKeys.indexOf(targetDay);
                }
                let itemIdx = -1;
                for (let i = 0; i < n; i++) {
                    if (items[i] && items[i].dayKey === targetDay) {
                        itemIdx = i;
                        break;
                    }
                }
                if (slotIdx < 0 && itemIdx < 0) return null;
                const x = slotIdx >= 0
                    ? frame.plotLeft + ((slotIdx + 0.5) / tsCfg.totalSlots) * frame.plotW
                    : items[itemIdx].cx;
                return { x, index: itemIdx, fallbackLabel: targetDay };
            }

            const ts = extTarget.ts;
            if (!Number.isFinite(ts) || ts < tsCfg.domainStart || ts > tsCfg.domainEnd) {
                return null;
            }
            const span = Math.max(1e-6, tsCfg.domainEnd - tsCfg.domainStart);
            const x = frame.plotLeft + ((ts - tsCfg.domainStart) / span) * frame.plotW;

            let matchIdx = -1;
            let nearestIdx = -1;
            let nearestDist = Infinity;
            for (let i = 0; i < n; i++) {
                const it = items[i];
                if (!it || it.visible === false) continue;
                if (Number.isFinite(it.tStart) && Number.isFinite(it.tEnd) && ts >= it.tStart && ts < it.tEnd) {
                    matchIdx = i;
                    break;
                }
                const dist = Math.abs(x - it.cx);
                if (dist < nearestDist) {
                    nearestDist = dist;
                    nearestIdx = i;
                }
            }
            if (matchIdx < 0) matchIdx = nearestIdx;
            return { x, index: matchIdx, fallbackLabel: '' };
        }

        _emitHoverChange() {
            const cb = this.options && this.options.onHoverChange;
            if (typeof cb !== 'function') return;
            if (this._hoverIndex < 0 || !this._lastLayout || this._lastLayout.isEmpty || this._lastLayout.isHorizontal) {
                cb(null);
                return;
            }
            const layout = this._lastLayout;
            const items = layout.type === 'bar' ? layout.bars : layout.points;
            const item = items && items[this._hoverIndex];
            if (!item || item.visible === false) {
                cb(null);
                return;
            }
            cb({
                index: this._hoverIndex,
                ts: typeof item.tsMid === 'number' ? item.tsMid : NaN,
                tStart: item.tStart,
                tEnd: item.tEnd,
                dayKey: item.dayKey || '',
                label: item.label,
                value: item.value,
                x: typeof item.cx === 'number' ? item.cx : item.x,
            });
        }

        _drawTooltip(ctx, cssW, cssH, anchorX, anchorY, titleText, seriesLabel, value, index, tooltipOpts) {
            const pad = typeof tooltipOpts.padding === 'number' ? tooltipOpts.padding : 8;
            const bg = tooltipOpts.backgroundColor || '#ffffff';
            const titleColor = tooltipOpts.titleColor || '#121923';
            const bodyColor = tooltipOpts.bodyColor || '#566477';
            const borderColor = tooltipOpts.borderColor || '#d6dde8';
            const borderWidth = typeof tooltipOpts.borderWidth === 'number' ? tooltipOpts.borderWidth : 1;

            const title = String(titleText ?? '');
            const body = this._formatSeriesBody(seriesLabel, value, titleText, index, tooltipOpts);

            ctx.save();
            ctx.font = `700 11px ${DEFAULT_FONT_FAMILY}`;
            const titleW = title ? ctx.measureText(title).width : 0;
            ctx.font = `500 11px ${DEFAULT_FONT_FAMILY}`;
            const bodyW = ctx.measureText(body).width;

            const boxW = Math.ceil(Math.max(titleW, bodyW) + pad * 2);
            const lineGap = title ? 4 : 0;
            const boxH = (title ? 13 : 0) + lineGap + 13 + pad * 2;

            const boxX = clamp(anchorX - boxW / 2, 4, Math.max(4, cssW - boxW - 4));
            let boxY = anchorY - boxH;
            if (boxY < 4) {
                boxY = clamp(anchorY + 18, 4, Math.max(4, cssH - boxH - 4));
            }

            drawRoundedRect(ctx, boxX, boxY, boxW, boxH, 6, 6, 6, 6);
            ctx.fillStyle = bg;
            ctx.fill();
            if (borderWidth > 0) {
                ctx.strokeStyle = borderColor;
                ctx.lineWidth = borderWidth;
                ctx.stroke();
            }

            ctx.textAlign = 'left';
            ctx.textBaseline = 'top';
            let textY = boxY + pad;
            if (title) {
                ctx.font = `700 11px ${DEFAULT_FONT_FAMILY}`;
                ctx.fillStyle = titleColor;
                ctx.fillText(title, boxX + pad, textY);
                textY += 13 + lineGap;
            }
            ctx.font = `500 11px ${DEFAULT_FONT_FAMILY}`;
            ctx.fillStyle = bodyColor;
            ctx.fillText(body, boxX + pad, textY);
            ctx.restore();
        }

        _findTimeScaleIndexAtX(mx, items) {
            let nearestIdx = -1;
            let nearestDist = Infinity;
            for (let i = 0; i < items.length; i++) {
                const it = items[i];
                if (!it || it.visible === false) continue;
                if (mx >= it.x0 && mx <= it.x1) {
                    return i;
                }
                const dist = Math.abs(mx - it.cx);
                if (dist < nearestDist) {
                    nearestDist = dist;
                    nearestIdx = i;
                }
            }
            return nearestIdx;
        }

        _handlePointerMove(ev) {
            if (this._destroyed || !this._lastLayout || this._lastLayout.isEmpty || !ev) return;
            const rect = typeof this.canvas.getBoundingClientRect === 'function'
                ? this.canvas.getBoundingClientRect()
                : { left: 0, top: 0 };
            const mx = (typeof ev.offsetX === 'number' && rect.left === 0 && rect.top === 0)
                ? ev.offsetX
                : (ev.clientX - rect.left);
            const my = (typeof ev.offsetY === 'number' && rect.left === 0 && rect.top === 0)
                ? ev.offsetY
                : (ev.clientY - rect.top);

            const layout = this._lastLayout;
            const frame = layout.frame;
            let nextIdx = -1;

            if (
                mx >= frame.plotLeft &&
                mx <= frame.plotRight &&
                my >= frame.plotTop &&
                my <= frame.plotBottom
            ) {
                if (layout.isHorizontal && layout.bars.length > 0) {
                    nextIdx = clamp(
                        Math.floor((my - frame.plotTop) / layout.slotH),
                        0,
                        layout.bars.length - 1
                    );
                } else if (layout.timeScale) {
                    const items = layout.type === 'bar' ? layout.bars : layout.points;
                    if (items && items.length > 0) {
                        nextIdx = this._findTimeScaleIndexAtX(mx, items);
                    }
                } else if (layout.type === 'bar' && layout.bars.length > 0) {
                    nextIdx = clamp(
                        Math.floor((mx - frame.plotLeft) / layout.slotW),
                        0,
                        layout.bars.length - 1
                    );
                } else if (layout.points && layout.points.length > 0) {
                    const n = layout.points.length;
                    if (n === 1) {
                        nextIdx = 0;
                    } else {
                        const ratio = (mx - frame.plotLeft) / frame.plotW;
                        nextIdx = clamp(Math.round(ratio * (n - 1)), 0, n - 1);
                    }
                }
            }

            if (nextIdx !== this._hoverIndex) {
                this._hoverIndex = nextIdx;
                this._repaintOverlayOnly();
                this._emitHoverChange();
            }
        }

        _handleKeyDown(ev) {
            if (this._destroyed || !this._lastLayout || !ev) return;
            const layout = this._lastLayout;

            if (ev.key === 'Escape') {
                if (this._hoverIndex !== -1) {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    this._hoverIndex = -1;
                    this._repaintOverlayOnly();
                    this._emitHoverChange();
                }
                return;
            }

            if (layout.isEmpty) return;

            const items = layout.isHorizontal
                ? layout.bars
                : (layout.type === 'bar' ? layout.bars : layout.points);
            const n = Array.isArray(items) ? items.length : 0;
            if (n <= 0) return;

            let nextIdx = this._hoverIndex;
            if (layout.isHorizontal) {
                if (ev.key === 'ArrowDown') {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    nextIdx = this._hoverIndex < 0 ? 0 : Math.min(n - 1, this._hoverIndex + 1);
                } else if (ev.key === 'ArrowUp') {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    nextIdx = this._hoverIndex < 0 ? n - 1 : Math.max(0, this._hoverIndex - 1);
                } else {
                    return;
                }
            } else {
                if (ev.key === 'ArrowRight') {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    nextIdx = this._hoverIndex < 0 ? 0 : Math.min(n - 1, this._hoverIndex + 1);
                } else if (ev.key === 'ArrowLeft') {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    nextIdx = this._hoverIndex < 0 ? n - 1 : Math.max(0, this._hoverIndex - 1);
                } else {
                    return;
                }
            }

            if (nextIdx !== this._hoverIndex) {
                this._hoverIndex = nextIdx;
                this._repaintOverlayOnly();
                this._emitHoverChange();
            }
        }

        _handlePointerLeave() {
            if (this._destroyed) return;
            if (this._hoverIndex !== -1) {
                this._hoverIndex = -1;
                this._repaintOverlayOnly();
                this._emitHoverChange();
            }
        }
    }

    Chart.selectTimeTickStride = selectTimeTickStride;
    root.Chart = Chart;
    if (typeof module !== 'undefined' && module.exports) {
        module.exports = { Chart };
    }
})(typeof globalThis !== 'undefined' ? globalThis : window);
