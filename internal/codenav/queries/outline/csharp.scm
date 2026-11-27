(class_declaration name: (identifier) @name) @definition.class
(interface_declaration name: (identifier) @name) @definition.interface
(method_declaration name: (identifier) @name) @definition.method
(declaration_list (field_declaration (variable_declaration (variable_declarator (identifier) @name))) @definition.variable)
