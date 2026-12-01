// 首次打开时跟随系统，选择外观后为后续预览保留偏好。
const systemAppearance = matchMedia('(prefers-color-scheme: dark)');
const previewAppearance = new URLSearchParams(location.search).get('theme');
const appearances = ['system', 'light', 'dark'];
let appearance = 'system';
try {
  const saved = localStorage.getItem('aura-design-appearance');
  if (appearances.includes(saved)) appearance = saved;
} catch {
  // 禁用本地存储时，外观仍可在当前窗口切换。
}
if (appearances.includes(previewAppearance)) appearance = previewAppearance;

function applyAppearance() {
  document.documentElement.dataset.theme = appearance === 'system'
    ? (systemAppearance.matches ? 'dark' : 'light')
    : appearance;
}
applyAppearance();
systemAppearance.addEventListener('change', applyAppearance);
document.addEventListener('DOMContentLoaded', () => {
  const picker = document.getElementById('appearance');
  picker.value = appearance;
  picker.onchange = () => {
    appearance = picker.value;
    applyAppearance();
    try {
      localStorage.setItem('aura-design-appearance', appearance);
    } catch {
      // 当前窗口已应用所选外观。
    }
  };
});
