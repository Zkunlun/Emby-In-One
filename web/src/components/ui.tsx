import { X, Ellipsis, Search } from 'lucide-react';
import { useEffect, useId, useRef, type ButtonHTMLAttributes, type ReactNode } from 'react';

export function Button({ variant = 'secondary', className = '', type = 'button', ...props }: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: 'primary' | 'secondary' | 'danger' | 'ghost' }) {
  return <button type={type} className={'button button-' + variant + ' ' + className} {...props} />;
}
export function IconButton({ label, children, ...props }: ButtonHTMLAttributes<HTMLButtonElement> & { label: string }) {
  return <Button {...props} variant="ghost" className="icon-button" aria-label={label} title={label}>{children}</Button>;
}
export function Pill({ tone = 'neutral', children, title }: { tone?: 'neutral' | 'good' | 'bad' | 'warn' | 'accent'; children: ReactNode; title?: string }) {
  return <span className={'pill pill-' + tone} title={title}>{children}</span>;
}
export function Field({ label, help, children }: { label: ReactNode; help?: ReactNode; children: ReactNode }) {
  return <label className="field"><span>{label}</span>{children}{help && <small>{help}</small>}</label>;
}
export function Toggle({ label, checked, onChange }: { label: string; checked: boolean; onChange: (value: boolean) => void }) {
  return <label className="toggle"><input type="checkbox" role="switch" checked={checked} onChange={event => onChange(event.target.checked)} />{label}</label>;
}
export function Notice({ children, tone = 'warn' }: { children: ReactNode; tone?: 'bad' | 'warn' | 'good' }) {
  return <div className={'notice notice-' + tone} role={tone === 'bad' ? 'alert' : 'status'}>{children}</div>;
}
export function Modal({ title, children, onClose, drawer = false, busy = false, label }: {
  title: string; children: ReactNode; onClose: () => void; drawer?: boolean; busy?: boolean; label?: string;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  useEffect(() => {
    const dialog = ref.current;
    if (!dialog) return;
    const trigger = document.activeElement;
    dialog.showModal();
    dialog.querySelector<HTMLElement>('[data-initial-focus]')?.focus();
    return () => {
      dialog.close();
      if (trigger instanceof HTMLElement && trigger.isConnected) trigger.focus();
    };
  }, []);
  return <dialog ref={ref} className={drawer ? 'dialog drawer' : 'dialog'} aria-label={label} aria-labelledby={label ? undefined : titleId}
    onCancel={event => { event.preventDefault(); if (!busy) onClose(); }}
    onClick={event => { if (event.target === event.currentTarget && !busy) onClose(); }}>
    <div className="dialog-inner">
      <div className="dialog-heading"><h2 id={titleId}>{title}</h2><IconButton label="关闭窗口" disabled={busy} onClick={onClose}><X /></IconButton></div>
      {children}
    </div>
  </dialog>;
}
export function DialogActions({ close, busy, label = '保存', children }: { close: () => void; busy: boolean; label?: string; children?: ReactNode }) {
  return <div className="dialog-actions">
    <Button onClick={close} disabled={busy}>取消</Button>{children}
    <Button type="submit" variant="primary" disabled={busy}>{busy ? '处理中…' : label}</Button>
  </div>;
}
export function Menu({ children, name }: { children: ReactNode; name: string }) {
  return <details className="row-menu" onBlur={event => {
    if (!event.currentTarget.contains(event.relatedTarget)) event.currentTarget.open = false;
  }} onKeyDown={event => {
    if (event.key === 'Escape' && event.currentTarget.open) {
      event.stopPropagation();
      event.currentTarget.open = false;
      event.currentTarget.querySelector('summary')?.focus();
    }
  }}>
    <summary aria-label={name} title={name}><Ellipsis /></summary>
    <div className="row-menu-items" onClick={event => {
      const target = event.target;
      if (target instanceof HTMLElement && target.closest('button')) {
        const menu = event.currentTarget.parentElement as HTMLDetailsElement;
        menu.open = false;
        menu.querySelector('summary')?.focus();
      }
    }}>{children}</div>
  </details>;
}
export function SearchBox({ value, onChange, label }: { value: string; onChange: (value: string) => void; label: string }) {
  return <label className="search-box"><Search aria-hidden="true" /><input type="search" aria-label={label} placeholder={label} value={value} onChange={event => onChange(event.target.value)} /></label>;
}
export function Empty({ children }: { children: ReactNode }) { return <div className="empty">{children}</div>; }
export function Section({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  return <section className="card"><div className="section-heading"><h2>{title}</h2>{action}</div>{children}</section>;
}
