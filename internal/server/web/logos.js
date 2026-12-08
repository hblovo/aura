// Aura 模型星系 · 各大 AI 公司与网关矢量徽标库（统一 24x24 viewBox，明暗双主题自适应）
(function () {
  const LOGOS = {
    aura: {
      color: "#818CF8",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <defs><linearGradient id="lg-aura" x1="0" y1="0" x2="24" y2="24" gradientUnits="userSpaceOnUse"><stop stop-color="#60A5FA"/><stop offset="0.5" stop-color="#818CF8"/><stop offset="1" stop-color="#A78BFA"/></linearGradient></defs>
        <ellipse cx="12" cy="12" rx="9.2" ry="4.6" transform="rotate(-30 12 12)" stroke="url(#lg-aura)" stroke-width="1.4" opacity="0.85"/>
        <ellipse cx="12" cy="12" rx="9.2" ry="4.6" transform="rotate(30 12 12)" stroke="url(#lg-aura)" stroke-width="1.4" opacity="0.55"/>
        <path d="M12 5.2L7.4 17.8M12 5.2L16.6 17.8M9 14h6" stroke="url(#lg-aura)" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>
      </svg>`
    },
    openai: {
      color: "#10A37F",
      svg: `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="M21.4 9.8a5.4 5.4 0 0 0-.46-4.44 5.47 5.47 0 0 0-5.9-2.62A5.46 5.46 0 0 0 10.92.9a5.48 5.48 0 0 0-5.22 3.79A5.44 5.44 0 0 0 2.06 7.3a5.49 5.49 0 0 0 .68 6.43 5.42 5.42 0 0 0 .46 4.44 5.47 5.47 0 0 0 5.9 2.62 5.45 5.45 0 0 0 4.12 1.84 5.48 5.48 0 0 0 5.22-3.79 5.44 5.44 0 0 0 3.64-2.62 5.48 5.48 0 0 0-.68-6.42Zm-8.18 11.4a4.06 4.06 0 0 1-2.61-.95l.13-.07 4.33-2.5a.7.7 0 0 0 .35-.61v-6.1l1.83 1.06a.07.07 0 0 1 .04.05v5.05a4.08 4.08 0 0 1-4.07 4.07ZM4.46 17.46a4.04 4.04 0 0 1-.49-2.73l.13.08 4.33 2.5a.7.7 0 0 0 .7 0l5.28-3.05v2.11a.07.07 0 0 1-.03.06l-4.37 2.52a4.08 4.08 0 0 1-5.55-1.49ZM3.32 8a4.05 4.05 0 0 1 2.13-1.78v5.15a.7.7 0 0 0 .35.6l5.28 3.05-1.83 1.06a.07.07 0 0 1-.07 0l-4.37-2.52A4.08 4.08 0 0 1 3.32 8Zm15.05 3.5-5.28-3.05 1.83-1.05a.07.07 0 0 1 .07 0l4.37 2.52a4.07 4.07 0 0 1-.63 7.35v-5.16a.7.7 0 0 0-.36-.61Zm1.82-2.74-.13-.08-4.33-2.5a.7.7 0 0 0-.7 0L9.75 9.23V7.12a.07.07 0 0 1 .03-.06l4.37-2.52a4.07 4.07 0 0 1 6.04 4.22ZM8.73 12.53 6.9 11.47a.07.07 0 0 1-.04-.05V6.37a4.07 4.07 0 0 1 6.68-3.13l-.13.07-4.33 2.5a.7.7 0 0 0-.35.61v6.11Zm1-2.15 2.35-1.36 2.35 1.36v2.71l-2.35 1.36-2.35-1.36v-2.71Z"/>
      </svg>`
    },
    anthropic: {
      color: "#D97757",
      svg: `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="M13.95 4.5h2.76l5.14 15h-2.82l-5.08-15Zm-6.64 0h2.85l5.15 15h-2.82l-1.04-3.22H6.02L4.98 19.5H2.15l5.16-15Zm.33 9.45h3.12L9.2 9.12l-1.56 4.83Z"/>
      </svg>`
    },
    google: {
      color: "#4285F4",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <defs><linearGradient id="lg-gem" x1="3" y1="3" x2="21" y2="21" gradientUnits="userSpaceOnUse"><stop stop-color="#4285F4"/><stop offset="0.52" stop-color="#8B5CF6"/><stop offset="1" stop-color="#EC4899"/></linearGradient></defs>
        <path d="M12 2.2c.68 5.2 4.6 9.12 9.8 9.8-5.2.68-9.12 4.6-9.8 9.8-.68-5.2-4.6-9.12-9.8-9.8 5.2-.68 9.12-4.6 9.8-9.8Z" fill="url(#lg-gem)"/>
      </svg>`
    },
    deepseek: {
      color: "#4D6BFE",
      svg: `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="M19.8 7.4c-.9.3-1.8.8-2.4 1.5-.8-2.1-3-3.6-5.7-3.6-3.7 0-6.7 2.8-6.7 6.3 0 2.5 1.5 4.6 3.7 5.6 1.5.7 3.3.9 5 .6 2.8-.5 5-2.6 5.6-5.3.3-1.2.2-2.2.8-3.2.4-.7.9-1.2 1.2-1.6-.4-.4-1-.5-1.5-.3Zm-8.2 3.4a1.15 1.15 0 1 1 0-2.3 1.15 1.15 0 0 1 0 2.3Zm-5.1 2.7c-.8-.3-1.5-.1-2 .4-.3.3-.6.7-.8 1.2 1.2.4 2.4.2 3.3-.5-.1-.4-.3-.8-.5-1.1Z"/>
      </svg>`
    },
    kimi: {
      color: "#6366F1",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <path d="M15.8 4.2a7.9 7.9 0 1 0 4.4 13.7A6.6 6.6 0 0 1 15.8 4.2Z" fill="currentColor"/>
        <circle cx="17.2" cy="7.5" r="2.2" fill="currentColor" opacity="0.65"/>
      </svg>`
    },
    zhipu: {
      color: "#2563EB",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <path d="M4.5 6.2h15L8.2 17.8h11.3" stroke="currentColor" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"/>
        <circle cx="5.4" cy="17.8" r="1.8" fill="currentColor"/>
        <circle cx="18.6" cy="6.2" r="1.8" fill="currentColor"/>
      </svg>`
    },
    qwen: {
      color: "#7C3AED",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <path d="M12 2.8 19.6 7.2v9.6L12 21.2 4.4 16.8V7.2L12 2.8Z" stroke="currentColor" stroke-width="1.9" stroke-linejoin="round"/>
        <path d="M12 6.8 16.4 9.3v5.4L12 17.2l-4.4-2.5V9.3L12 6.8Z" fill="currentColor" opacity="0.28"/>
        <path d="M12 8.2v7.6M8.7 10.1l6.6 3.8M15.3 10.1l-6.6 3.8" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>
      </svg>`
    },
    minimax: {
      color: "#E11D48",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <rect x="3.2" y="9.2" width="2.5" height="6.6" rx="1.25" fill="currentColor"/>
        <rect x="7.4" y="5.4" width="2.5" height="13.2" rx="1.25" fill="currentColor"/>
        <rect x="11.6" y="7.8" width="2.5" height="9.4" rx="1.25" fill="currentColor" opacity="0.85"/>
        <rect x="15.8" y="4.5" width="2.5" height="15" rx="1.25" fill="currentColor"/>
        <rect x="20" y="9.6" width="2.2" height="5.8" rx="1.1" fill="currentColor" opacity="0.75"/>
      </svg>`
    },
    xai: {
      color: "#64748B",
      svg: `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="M4.2 4.5h3.5l5.1 7.2 5.4-7.2h2.7l-6.8 9 7.2 10h-3.5l-5.5-7.7-5.8 7.7H3.8l7.2-9.6-6.8-9.4Z"/>
      </svg>`
    },
    mistral: {
      color: "#F97316",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <rect x="3" y="4.5" width="3.5" height="3.2" fill="#FACC15"/>
        <rect x="17.5" y="4.5" width="3.5" height="3.2" fill="#FACC15"/>
        <rect x="3" y="8.4" width="7" height="3.2" fill="#FB923C"/>
        <rect x="14" y="8.4" width="7" height="3.2" fill="#FB923C"/>
        <rect x="3" y="12.3" width="18" height="3.2" fill="#F97316"/>
        <rect x="3" y="16.2" width="3.5" height="3.3" fill="#EA580C"/>
        <rect x="10.25" y="16.2" width="3.5" height="3.3" fill="#EF4444"/>
        <rect x="17.5" y="16.2" width="3.5" height="3.3" fill="#EA580C"/>
      </svg>`
    },
    openrouter: {
      color: "#8B5CF6",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <circle cx="5.2" cy="12" r="2.3" fill="currentColor"/>
        <path d="M7.5 12h3.2c2.2 0 2.5-5.2 5.4-5.2h2.4M7.5 12h3.2c2.2 0 2.5 5.2 5.4 5.2h2.4" stroke="currentColor" stroke-width="2" stroke-linecap="round"/>
        <path d="m16.6 4.4 2.8 2.4-2.8 2.4M16.6 14.8l2.8 2.4-2.8 2.4" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"/>
      </svg>`
    },
    ollama: {
      color: "#0EA5E9",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <path d="M8.4 4.2c.9 0 1.6 1.2 1.8 2.8h3.6c.2-1.6.9-2.8 1.8-2.8 1 0 1.6 1.5 1.4 3.5 1.3 1.1 2 2.9 2 4.9 0 3.7-2.9 6.6-7 6.6s-7-2.9-7-6.6c0-2 .7-3.8 2-4.9-.2-2 .4-3.5 1.4-3.5Z" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round"/>
        <circle cx="9.6" cy="12" r="1.15" fill="currentColor"/>
        <circle cx="14.4" cy="12" r="1.15" fill="currentColor"/>
        <path d="M10.8 14.7c.4.5 2 .5 2.4 0" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"/>
      </svg>`
    },
    magpie: {
      color: "#7388ce",
      svg: `<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="m2 21 6.6-9.9c1.6-2.6 4.4-3.6 6.7-3.6.6-2.5 2.4-3.7 4.3-2.5l1.1 1.2 2 1-2.3.6c-.4 3.8-3.1 7.4-7.2 8.2l-3.7-.1L2 21Z"/>
        <path d="M9.3 13.4c2.4-3.1 4.7-4.1 7.3-4.3-1.1 2.6-3.3 4.3-7.3 4.3Z" fill="white"/>
      </svg>`
    },
    custom: {
      color: "#6366F1",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <rect x="3.5" y="4.5" width="17" height="15" rx="3.5" stroke="currentColor" stroke-width="1.8"/>
        <path d="m8 10 2.6 2-2.6 2M12.5 14h3.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>
      </svg>`
    },
    route: {
      color: "#10B981",
      svg: `<svg viewBox="0 0 24 24" fill="none" aria-hidden="true">
        <circle cx="5.5" cy="6.5" r="2.2" fill="currentColor"/>
        <circle cx="18.5" cy="12" r="2.2" fill="currentColor"/>
        <circle cx="5.5" cy="17.5" r="2.2" fill="currentColor" opacity="0.6"/>
        <path d="M7.7 6.5h3.5c2 0 2.5 5.5 5.1 5.5M7.7 17.5h3.5c2 0 2.5-5.5 5.1-5.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/>
      </svg>`
    }
  };

  let gradientSeq = 0;
  window.AURA_LOGOS = LOGOS;
  window.renderCompanyLogo = function renderCompanyLogo(id, size = 18) {
    const entry = LOGOS[id] || LOGOS.custom;
    let svg = entry.svg;
    if (svg.includes('id="lg-')) {
      const uid = ++gradientSeq;
      svg = svg
        .replace(/id="(lg-[^"]+)"/g, (_, gid) => `id="${gid}-${uid}"`)
        .replace(/url\(#(lg-[^)]+)\)/g, (_, gid) => `url(#${gid}-${uid})`);
    }
    return `<span class="company-logo" style="--logo-color:${entry.color};width:${size}px;height:${size}px">${svg}</span>`;
  };
})();
