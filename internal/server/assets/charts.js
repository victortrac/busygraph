/*!
 * BusyGraph Charts - Zero-dependency Canvas 2D chart renderer.
 * Supports line, vertical bar, and horizontal bar charts with HiDPI scaling,
 * ResizeObserver responsiveness, automatic label thinning, empty-state plots,
 * unit-aware ticks/tooltips, pointer hover, and keyboard inspection.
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
            this._destroyed = false;
            this._lastLayout = null;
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
                            this._render();
                        }
                    });
                    this._resizeObserver.observe(observeTarget);
                } else if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
                    this._boundResize = () => {
                        if (!this._destroyed) {
                            this._render();
                        }
                    };
                    window.addEventListener('resize', this._boundResize);
                }
            }

            canvas.__busygraphChart = this;
            this._render();
        }

        update(_mode) {
            if (this._destroyed) return;
            this.config.data = this.data;
            this.config.options = this.options;
            const labels = (this.data && Array.isArray(this.data.labels)) ? this.data.labels : [];
            if (this._hoverIndex >= labels.length) {
                this._hoverIndex = -1;
            }
            this._render();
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

            if (this.canvas.width !== pixelW) this.canvas.width = pixelW;
            if (this.canvas.height !== pixelH) this.canvas.height = pixelH;

            return { cssW, cssH, dpr };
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
            const rawEmptyText = typeof plugins.emptyText === 'string' ? plugins.emptyText.trim() : '';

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
                emptyText: rawEmptyText,
                tooltip: plugins.tooltip || {},
            };
        }

        _render() {
            if (this._destroyed) return;
            const { cssW, cssH, dpr } = this._measureViewport();
            const ctx = this.ctx;

            ctx.setTransform(1, 0, 0, 1, 0, 0);
            ctx.scale(dpr, dpr);
            ctx.clearRect(0, 0, cssW, cssH);

            const labels = (this.data && Array.isArray(this.data.labels)) ? this.data.labels : [];
            const datasets = (this.data && Array.isArray(this.data.datasets)) ? this.data.datasets : [];
            const dataset = datasets[0] || { label: '', data: [] };
            const rawValues = Array.isArray(dataset.data) ? dataset.data : [];
            const count = labels.length;
            const values = new Array(count);
            for (let i = 0; i < count; i++) {
                const v = Number(rawValues[i]);
                values[i] = Number.isFinite(v) ? Math.max(0, v) : 0;
            }

            const chartType = (this.config && this.config.type) || 'line';
            const isHorizontal = chartType === 'bar' && Boolean(this.options && this.options.indexAxis === 'y');
            const style = this._resolveStyle();

            if (style.emptyText && (count === 0 || values.every((v) => v <= 0))) {
                this._hoverIndex = -1;
                this._renderEmptyState(ctx, cssW, cssH, chartType, isHorizontal, style);
                return;
            }

            if (isHorizontal) {
                this._renderHorizontalBar(ctx, cssW, cssH, labels, values, dataset, style);
            } else if (chartType === 'bar') {
                this._renderVerticalBar(ctx, cssW, cssH, labels, values, dataset, style);
            } else {
                this._renderLine(ctx, cssW, cssH, labels, values, dataset, style);
            }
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
            const padRight = 12;
            const padBottom = Math.max(22, style.xFontSize + 12);
            const padLeft = Math.ceil(maxYWidth) + 12;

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

        _renderLine(ctx, cssW, cssH, labels, values, dataset, style) {
            const targetYTicks = clamp(Math.floor(cssH / 38), 3, 6);
            const yScale = computeNiceScale(values, style.yMaxTicksLimit || targetYTicks);
            const frame = this._drawCartesianFrame(ctx, cssW, cssH, yScale, style);
            const n = labels.length;

            const points = new Array(n);
            const xPositions = new Array(n);
            for (let i = 0; i < n; i++) {
                const x = n === 1
                    ? frame.plotLeft + frame.plotW / 2
                    : frame.plotLeft + (i / (n - 1)) * frame.plotW;
                const y = frame.plotBottom - (values[i] / yScale.max) * frame.plotH;
                xPositions[i] = x;
                points[i] = { x, y, value: values[i], label: labels[i] };
            }

            const visibleXIndices = this._selectCategoryIndices(
                ctx,
                labels,
                frame.plotW,
                style.xFontSize,
                style.xMaxTicksLimit,
                xPositions,
                style
            );
            this._drawXLabelsAndGrid(ctx, cssW, labels, visibleXIndices, xPositions, frame, style);

            if (n > 0) {
                const tension = typeof dataset.tension === 'number' ? dataset.tension : 0.25;
                const strokeColor = dataset.borderColor || '#2563eb';
                const fillColor = dataset.backgroundColor || 'rgba(37, 99, 235, 0.14)';
                const lineWidth = dataset.borderWidth || 2;

                ctx.save();
                ctx.beginPath();
                ctx.rect(frame.plotLeft, frame.plotTop - 2, frame.plotW, frame.plotH + 4);
                ctx.clip();

                if (dataset.fill && n >= 2) {
                    ctx.beginPath();
                    traceMonotonePath(ctx, points, tension);
                    ctx.lineTo(points[n - 1].x, frame.plotBottom);
                    ctx.lineTo(points[0].x, frame.plotBottom);
                    ctx.closePath();
                    ctx.fillStyle = fillColor;
                    ctx.fill();
                }

                if (n >= 2) {
                    ctx.beginPath();
                    traceMonotonePath(ctx, points, tension);
                    ctx.strokeStyle = strokeColor;
                    ctx.lineWidth = lineWidth;
                    ctx.lineJoin = 'round';
                    ctx.lineCap = 'round';
                    ctx.stroke();
                }
                ctx.restore();

                const baseRadius = typeof dataset.pointRadius === 'number'
                    ? dataset.pointRadius
                    : (n === 1 ? 3 : 0);
                if (baseRadius > 0 || n === 1) {
                    const r = Math.max(baseRadius, n === 1 ? 3 : 0);
                    ctx.fillStyle = dataset.pointBackgroundColor || strokeColor;
                    for (let i = 0; i < n; i++) {
                        ctx.beginPath();
                        ctx.arc(points[i].x, points[i].y, r, 0, Math.PI * 2);
                        ctx.fill();
                    }
                }

                if (this._hoverIndex >= 0 && this._hoverIndex < n) {
                    const hp = points[this._hoverIndex];
                    const hoverR = dataset.pointHoverRadius || 4;

                    ctx.save();
                    ctx.strokeStyle = style.xBorderColor;
                    ctx.lineWidth = 1;
                    ctx.beginPath();
                    ctx.moveTo(Math.round(hp.x) + 0.5, frame.plotTop);
                    ctx.lineTo(Math.round(hp.x) + 0.5, frame.plotBottom);
                    ctx.stroke();

                    ctx.beginPath();
                    ctx.arc(hp.x, hp.y, hoverR, 0, Math.PI * 2);
                    ctx.fillStyle = dataset.pointBackgroundColor || strokeColor;
                    ctx.fill();
                    ctx.lineWidth = 2;
                    ctx.strokeStyle = style.tooltip.backgroundColor || '#ffffff';
                    ctx.stroke();
                    ctx.restore();

                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        hp.x,
                        hp.y - 10,
                        hp.label,
                        dataset.label,
                        hp.value,
                        this._hoverIndex,
                        style.tooltip
                    );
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
                visibleXIndices,
            };
        }

        _renderVerticalBar(ctx, cssW, cssH, labels, values, dataset, style) {
            const targetYTicks = clamp(Math.floor(cssH / 38), 3, 6);
            const yScale = computeNiceScale(values, style.yMaxTicksLimit || targetYTicks);
            const frame = this._drawCartesianFrame(ctx, cssW, cssH, yScale, style);
            const n = labels.length;

            const slotW = n > 0 ? frame.plotW / n : frame.plotW;
            const xPositions = new Array(n);
            for (let i = 0; i < n; i++) {
                xPositions[i] = frame.plotLeft + (i + 0.5) * slotW;
            }

            const visibleXIndices = this._selectCategoryIndices(
                ctx,
                labels,
                frame.plotW,
                style.xFontSize,
                style.xMaxTicksLimit,
                xPositions,
                style
            );
            this._drawXLabelsAndGrid(ctx, cssW, labels, visibleXIndices, xPositions, frame, style);

            const bars = new Array(n);
            if (n > 0) {
                const fillColor = dataset.backgroundColor || '#2563eb';
                const borderColor = dataset.borderColor || '';
                const borderWidth = dataset.borderWidth || 0;
                const radius = dataset.borderRadius || 0;
                const barW = slotW > 6
                    ? Math.min(42, slotW * 0.72)
                    : Math.max(1, slotW - (slotW > 2.5 ? 0.8 : 0.2));

                for (let i = 0; i < n; i++) {
                    const val = values[i];
                    const barH = (val / yScale.max) * frame.plotH;
                    const cx = xPositions[i];
                    const bx = cx - barW / 2;
                    const by = frame.plotBottom - barH;
                    bars[i] = { x: bx, y: by, w: barW, h: barH, cx, value: val, label: labels[i] };

                    if (this._hoverIndex === i) {
                        ctx.save();
                        ctx.strokeStyle = style.xBorderColor;
                        ctx.lineWidth = 1;
                        ctx.beginPath();
                        ctx.moveTo(Math.round(cx) + 0.5, frame.plotTop);
                        ctx.lineTo(Math.round(cx) + 0.5, frame.plotBottom);
                        ctx.stroke();
                        ctx.restore();
                    }

                    if (barH > 0) {
                        drawRoundedRect(ctx, bx, by, barW, barH, radius, radius, 0, 0);
                        ctx.fillStyle = fillColor;
                        ctx.fill();

                        if (borderWidth > 0 && borderColor && borderColor !== fillColor && barW >= 3) {
                            ctx.strokeStyle = borderColor;
                            ctx.lineWidth = borderWidth;
                            ctx.stroke();
                        }

                        if (this._hoverIndex === i) {
                            ctx.save();
                            ctx.globalAlpha = 0.2;
                            ctx.fillStyle = borderColor || '#ffffff';
                            ctx.fill();
                            ctx.restore();
                        }
                    }
                }

                if (this._hoverIndex >= 0 && this._hoverIndex < n) {
                    const hb = bars[this._hoverIndex];
                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        hb.cx,
                        Math.min(hb.y, frame.plotBottom - 6) - 8,
                        hb.label,
                        dataset.label,
                        hb.value,
                        this._hoverIndex,
                        style.tooltip
                    );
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
                visibleXIndices,
            };
        }

        _renderHorizontalBar(ctx, cssW, cssH, labels, values, dataset, style) {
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
                    bars[i] = { x: bx, y: by, w: barW, h: barH, cy, value: val, label: catLabels[i] };

                    if (this._hoverIndex === i) {
                        ctx.save();
                        ctx.fillStyle = style.yGridColor;
                        ctx.fillRect(plotLeft, plotTop + i * slotH, plotW, slotH);
                        ctx.restore();
                    }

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

                        if (this._hoverIndex === i) {
                            ctx.save();
                            ctx.globalAlpha = 0.2;
                            ctx.fillStyle = borderColor || '#ffffff';
                            ctx.fill();
                            ctx.restore();
                        }
                    }
                }

                if (this._hoverIndex >= 0 && this._hoverIndex < n) {
                    const hb = bars[this._hoverIndex];
                    this._drawTooltip(
                        ctx,
                        cssW,
                        cssH,
                        Math.min(plotRight - 8, hb.x + hb.w + 8),
                        hb.cy - 8,
                        hb.label,
                        dataset.label,
                        hb.value,
                        this._hoverIndex,
                        style.tooltip
                    );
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
                visibleYIndices,
            };
        }

        _drawTooltip(ctx, cssW, cssH, anchorX, anchorY, titleText, seriesLabel, value, index, tooltipOpts) {
            const pad = typeof tooltipOpts.padding === 'number' ? tooltipOpts.padding : 8;
            const bg = tooltipOpts.backgroundColor || '#ffffff';
            const titleColor = tooltipOpts.titleColor || '#121923';
            const bodyColor = tooltipOpts.bodyColor || '#566477';
            const borderColor = tooltipOpts.borderColor || '#d6dde8';
            const borderWidth = typeof tooltipOpts.borderWidth === 'number' ? tooltipOpts.borderWidth : 1;

            const title = String(titleText ?? '');
            let body;
            if (typeof tooltipOpts.formatValue === 'function') {
                const customVal = String(tooltipOpts.formatValue(value, titleText, index) ?? '');
                if (
                    !seriesLabel ||
                    tooltipOpts.displaySeriesLabel === false ||
                    customVal.toLowerCase().startsWith(String(seriesLabel).toLowerCase())
                ) {
                    body = customVal;
                } else {
                    body = `${seriesLabel}: ${customVal}`;
                }
            } else {
                const formattedVal = formatNumber(value);
                body = seriesLabel ? `${seriesLabel}: ${formattedVal}` : formattedVal;
            }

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
                this._render();
            }
        }

        _handleKeyDown(ev) {
            if (this._destroyed || !this._lastLayout || !ev) return;
            const layout = this._lastLayout;

            if (ev.key === 'Escape') {
                if (this._hoverIndex !== -1) {
                    if (typeof ev.preventDefault === 'function') ev.preventDefault();
                    this._hoverIndex = -1;
                    this._render();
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
                this._render();
            }
        }

        _handlePointerLeave() {
            if (this._destroyed) return;
            if (this._hoverIndex !== -1) {
                this._hoverIndex = -1;
                this._render();
            }
        }
    }

    root.Chart = Chart;
    if (typeof module !== 'undefined' && module.exports) {
        module.exports = { Chart };
    }
})(typeof globalThis !== 'undefined' ? globalThis : window);
