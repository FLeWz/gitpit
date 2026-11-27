(function_declaration name: (identifier) @name) @definition.function
(class_declaration name: (identifier) @name) @definition.class
(method_definition name: (property_identifier) @name) @definition.method
(program (lexical_declaration "const" (variable_declarator name: (identifier) @name)) @definition.constant)
(program (lexical_declaration "let" (variable_declarator name: (identifier) @name)) @definition.variable)
(program (variable_declaration (variable_declarator name: (identifier) @name)) @definition.variable)
(program (export_statement (lexical_declaration "const" (variable_declarator name: (identifier) @name))) @definition.constant)
(program (export_statement (lexical_declaration "let" (variable_declarator name: (identifier) @name))) @definition.variable)
(program (export_statement (variable_declaration (variable_declarator name: (identifier) @name))) @definition.variable)
