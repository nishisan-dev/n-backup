// Copyright (c) 2025 Nishisan. All rights reserved.
// Use of this source code is governed by the N-Backup License (Non-Commercial Evaluation)
// that can be found in the LICENSE file.

package agent

import "testing"

// TestScanner_IsExcluded_MultiSegmentGlobstar garante que padrões "/**" com
// prefixo multi-segmento (ex: "var/log/**") realmente excluem o diretório e seu
// conteúdo. Antes do fix, o prefixo era casado contra componentes individuais,
// nunca casando, e a exclusão era silenciosamente inócua.
func TestScanner_IsExcluded_MultiSegmentGlobstar(t *testing.T) {
	s := NewScanner([]string{"/"}, []string{"var/log/**"})

	cases := []struct {
		relPath string
		isDir   bool
		want    bool
	}{
		{"var/log", true, true},               // o próprio diretório
		{"var/log/app.log", false, true},      // arquivo direto
		{"var/log/nginx/access", false, true}, // aninhado
		{"var/logs/app.log", false, false},    // prefixo parecido, não casa
		{"var/other.log", false, false},       // fora do prefixo
		{"home/user/file", false, false},      // não relacionado
	}
	for _, c := range cases {
		if got := s.isExcluded(c.relPath, c.isDir); got != c.want {
			t.Errorf("isExcluded(%q, dir=%v) = %v, want %v", c.relPath, c.isDir, got, c.want)
		}
	}
}

// TestScanner_IsExcluded_SingleComponentGlobstar preserva o comportamento de
// padrões "/**" de um único componente: excluir um diretório com aquele nome em
// qualquer nível da árvore.
func TestScanner_IsExcluded_SingleComponentGlobstar(t *testing.T) {
	s := NewScanner([]string{"/"}, []string{"node_modules/**"})

	cases := []struct {
		relPath string
		want    bool
	}{
		{"node_modules", true},
		{"node_modules/pkg/index.js", true},
		{"app/node_modules/pkg/index.js", true},
		{"app/src/index.js", false},
	}
	for _, c := range cases {
		if got := s.isExcluded(c.relPath, false); got != c.want {
			t.Errorf("isExcluded(%q) = %v, want %v", c.relPath, got, c.want)
		}
	}
}
