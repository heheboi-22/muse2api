import { useState } from 'react';
import { Button } from '@astryxdesign/core/Button';
import { Check, Copy } from 'lucide-react';

interface CodeBlockProps {
  code: string;
  label?: string;
}

export function CodeBlock({ code, label }: CodeBlockProps) {
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1800);
    } catch {
      // ignore clipboard errors
    }
  };

  return (
    <div className="m2a-code-wrap">
      <div className="m2a-code-bar">
        <span>{label || 'code'}</span>
        <Button
          label={copied ? 'Copied' : 'Copy'}
          variant="ghost"
          size="sm"
          icon={copied ? <Check size={13} /> : <Copy size={13} />}
          onClick={handleCopy}
        />
      </div>
      <pre className="m2a-code-pre">{code}</pre>
    </div>
  );
}
